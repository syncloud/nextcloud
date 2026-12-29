package installer

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/syncloud/golib/config"
	"github.com/syncloud/golib/linux"
	"github.com/syncloud/golib/platform"
	"go.uber.org/zap"
)

const (
	App        = "nextcloud"
	UserName   = "nextcloud"
	DbName     = "nextcloud"
	DbUser     = "nextcloud"
	DbPassword = "nextcloud"
	PsqlPort   = 5436

	SignalingSecretsFile  = "signaling.secrets"
	ConfigureDoneMarker   = ".configure-done"
	RefreshNeededMarker   = ".refresh-needed"
	RepairAttemptsFile    = ".repair-attempts"
	LdapDeferredMarker    = ".ldap-deferred"
	StatusPageFile        = "syncloud-status.html"
	UpgradingPage         = "syncloud-maintenance.html"
	UpgradeFailedPage     = "syncloud-upgrade-failed.html"
	MaxRepairAttempts     = 3
	MaxAppDisableAttempts = 3
	DisabledAppsFile      = ".disabled-apps"
)

type Installer struct {
	appDir               string
	commonDir            string
	dataDir              string
	configDir            string
	extraAppsDir         string
	ncConfigPath         string
	ncConfigFile         string
	signalingSecretsPath string
	platformClient       *platform.Client
	executor             *Executor
	database             *Database
	occ                  *OCConsole
	ocConfig             *OCConfig
	cron                 *Cron
	logger               *zap.Logger
}

func New(logger *zap.Logger) *Installer {
	appDir := fmt.Sprintf("/snap/%s/current", App)
	commonDir := fmt.Sprintf("/var/snap/%s/common", App)
	dataDir := fmt.Sprintf("/var/snap/%s/current", App)
	configDir := path.Join(dataDir, "config")
	executor := NewExecutor(logger)
	occ := NewOCConsole(appDir, executor, logger)
	return &Installer{
		appDir:               appDir,
		commonDir:            commonDir,
		dataDir:              dataDir,
		configDir:            configDir,
		extraAppsDir:         path.Join(dataDir, "extra-apps"),
		ncConfigPath:         path.Join(dataDir, "nextcloud", "config"),
		ncConfigFile:         path.Join(dataDir, "nextcloud", "config", "config.php"),
		signalingSecretsPath: path.Join(dataDir, SignalingSecretsFile),
		platformClient:       platform.New(),
		executor:             executor,
		database:             NewDatabase(appDir, dataDir, configDir, DbUser, PsqlPort, executor, logger),
		occ:                  occ,
		ocConfig:             NewOCConfig(occ, logger),
		cron:                 NewCron(UserName, executor, logger),
		logger:               logger,
	}
}

func (i *Installer) installConfig() error {
	secrets, err := loadOrCreateSignalingSecrets(i.signalingSecretsPath)
	if err != nil {
		return err
	}

	domain, err := i.platformClient.GetAppDomainName(App)
	if err != nil {
		return err
	}

	memoryMB, err := totalMemoryMB()
	if err != nil {
		return err
	}
	sharedBuffersMB, effectiveCacheMB := postgresMemoryMB(memoryMB)
	i.logger.Info("postgresql memory", zap.Int64("total_mb", memoryMB), zap.Int64("shared_buffers_mb", sharedBuffersMB), zap.Int64("effective_cache_size_mb", effectiveCacheMB))

	variables := Variables{
		AppDir:                   i.appDir,
		CommonDir:                i.commonDir,
		DataDir:                  i.dataDir,
		DbPsqlPort:               PsqlPort,
		DatabaseDir:              i.database.DatabaseDir(),
		ConfigDir:                i.configDir,
		Domain:                   domain,
		SignalingSessionHashkey:  secrets.SessionHashkey,
		SignalingSessionBlockkey: secrets.SessionBlockkey,
		SignalingInternalSecret:  secrets.InternalSecret,
		SignalingBackendSecret:   secrets.BackendSecret,
		PsqlSharedBuffersMB:      sharedBuffersMB,
		PsqlEffectiveCacheMB:     effectiveCacheMB,
	}

	if err := config.Generate(path.Join(i.appDir, "config"), i.configDir, variables); err != nil {
		return err
	}

	for _, dir := range []string{
		i.ncConfigPath,
		path.Join(i.commonDir, "log"),
		path.Join(i.commonDir, "nginx"),
		i.extraAppsDir,
	} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}

	return i.fixPermissions()
}

func (i *Installer) Install() error {
	if err := linux.CreateUser(UserName); err != nil {
		return err
	}
	if _, err := i.platformClient.InitStorage(App, UserName); err != nil {
		return err
	}
	if err := i.installConfig(); err != nil {
		return err
	}

	defaultConfig := path.Join(i.configDir, "config.php")
	if err := copyFile(defaultConfig, i.ncConfigFile); err != nil {
		return err
	}
	if err := i.fixConfigPermission(); err != nil {
		return err
	}

	if err := i.database.Init(); err != nil {
		return err
	}
	return i.database.InitConfig()
}

func (i *Installer) PreRefresh() error {
	i.logger.Info("pre-refresh: starting database backup (pg_dumpall)")
	if err := i.database.Backup(); err != nil {
		return err
	}
	i.logger.Info("pre-refresh: backup done")
	return nil
}

func (i *Installer) PostRefresh() error {
	i.logger.Info("post-refresh: clearing configure-done marker")
	if err := os.Remove(path.Join(i.dataDir, ConfigureDoneMarker)); err != nil && !os.IsNotExist(err) {
		return err
	}
	i.logger.Info("post-refresh: writing refresh-needed marker")
	if err := os.WriteFile(path.Join(i.dataDir, RefreshNeededMarker), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0644); err != nil {
		return err
	}
	i.logger.Info("post-refresh: init platform storage")
	if _, err := i.platformClient.InitStorage(App, UserName); err != nil {
		return err
	}
	i.logger.Info("post-refresh: install config templates")
	if err := i.installConfig(); err != nil {
		return err
	}
	i.logger.Info("post-refresh: migrate nextcloud config.php")
	if err := i.migrateNextcloudConfig(); err != nil {
		return err
	}
	if err := i.fixVersionSpecificDbHost(); err != nil {
		return err
	}
	i.logger.Info("post-refresh: migrate legacy dbuser if needed")
	if err := i.migrateLegacyDbUser(); err != nil {
		return err
	}
	i.logger.Info("post-refresh: removing old database cluster")
	if err := i.database.Remove(); err != nil {
		return err
	}
	i.logger.Info("post-refresh: initdb new database cluster")
	if err := i.database.Init(); err != nil {
		return err
	}
	i.logger.Info("post-refresh: copying postgresql.conf into new cluster")
	if err := i.database.InitConfig(); err != nil {
		return err
	}
	i.logger.Info("post-refresh: removing legacy file-based nextcloud logs")
	if err := i.removeLegacyLogs(); err != nil {
		return err
	}
	i.logger.Info("post-refresh: done")
	return nil
}

func (i *Installer) removeLegacyLogs() error {
	logDir := path.Join(i.commonDir, "log")
	matches, err := filepath.Glob(path.Join(logDir, "nextcloud.log*"))
	if err != nil {
		return err
	}
	for _, p := range matches {
		i.logger.Info("removing legacy log file", zap.String("path", p))
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (i *Installer) Configure() error {
	i.logger.Info("configure: start")
	storageDir, err := i.platformClient.GetAppStorageDir(App)
	if err != nil {
		return err
	}
	if err := i.cron.Remove(); err != nil {
		return err
	}
	dbUpgradePending := false
	if i.installed() {
		i.logger.Info("configure: existing install detected, running upgrade")
		var err error
		dbUpgradePending, err = i.upgrade(storageDir)
		if err != nil {
			return err
		}
	} else {
		i.logger.Info("configure: no existing install, running initialize")
		if err := i.initialize(storageDir); err != nil {
			return err
		}
		if err := i.setMailDefaults(); err != nil {
			return err
		}
	}
	i.logger.Info("configure: upgrade/initialize done, applying post-config")

	if dbUpgradePending {
		i.logger.Info("configure: db upgrade pending, deferring ldap config to repair-service")
	} else if err := i.RunLdapSetEmailAttribute(); err != nil {
		return err
	}
	if _, err := i.occ.Run("config:system:set", "apps_paths", "1", "path", "--value="+i.extraAppsDir); err != nil {
		return err
	}
	if _, err := i.occ.Run("config:system:set", "dbhost", "--value="+i.database.DatabaseHost()); err != nil {
		return err
	}

	if err := i.cron.Create(); err != nil {
		return err
	}

	for _, args := range [][]string{
		{"config:system:set", "memcache.local", "--value=\\OC\\Memcache\\APCu"},
		{"config:system:set", "redis", "host", "--value=/var/snap/nextcloud/current/redis.sock"},
		{"config:system:set", "redis", "port", "--value=0"},
		{"config:system:set", "memcache.distributed", "--value=\\OC\\Memcache\\Redis"},
		{"config:system:set", "memcache.locking", "--value=\\OC\\Memcache\\Redis"},
		{"config:system:set", "maintenance_window_start", "--value=1"},
	} {
		if _, err := i.occ.Run(args...); err != nil {
			return err
		}
	}

	if err := i.ocConfig.SetValue("loglevel", "2"); err != nil {
		return err
	}
	if err := i.ocConfig.SetValue("log_type", "syslog"); err != nil {
		return err
	}
	if err := i.ocConfig.SetValue("syslog_tag", "nextcloud"); err != nil {
		return err
	}
	realStorage, err := filepath.EvalSymlinks(storageDir)
	if err != nil {
		realStorage = storageDir
	}
	if err := i.ocConfig.SetValue("datadirectory", realStorage); err != nil {
		return err
	}

	if _, err := i.occ.Run("app:disable", "logreader"); err != nil {
		return err
	}
	if _, err := i.occ.Run("app:disable", "app_api"); err != nil {
		return err
	}
	if err := i.AccessChange(); err != nil {
		return err
	}
	if err := i.fixPermissions(); err != nil {
		return err
	}
	i.logger.Info("configure: writing configure-done marker")
	return os.WriteFile(path.Join(i.dataDir, ConfigureDoneMarker), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0644)
}

func (i *Installer) setMailDefaults() error {
	if err := i.ocConfig.SetValue("mail_smtpmode", "smtp"); err != nil {
		return err
	}
	if err := i.ocConfig.SetValue("mail_smtphost", "localhost:25"); err != nil {
		return err
	}
	return i.ocConfig.SetValue("mail_smtpauth", "false")
}

func (i *Installer) NextcloudInstalled() bool {
	return i.installed()
}

func (i *Installer) ConfigureDoneMarkerPath() string {
	return path.Join(i.dataDir, ConfigureDoneMarker)
}

func (i *Installer) RefreshNeeded() bool {
	_, err := os.Stat(path.Join(i.dataDir, RefreshNeededMarker))
	return err == nil
}

func (i *Installer) ClearRefreshNeeded() error {
	if err := os.Remove(path.Join(i.dataDir, RefreshNeededMarker)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (i *Installer) MarkLdapDeferred() error {
	return os.WriteFile(path.Join(i.dataDir, LdapDeferredMarker), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0644)
}

func (i *Installer) LdapDeferred() bool {
	_, err := os.Stat(path.Join(i.dataDir, LdapDeferredMarker))
	return err == nil
}

func (i *Installer) ClearLdapDeferred() error {
	if err := os.Remove(path.Join(i.dataDir, LdapDeferredMarker)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (i *Installer) ShowUpgradingPage() error {
	return i.writeStatusPage(UpgradingPage)
}

func (i *Installer) ShowUpgradeFailedPage() error {
	return i.writeStatusPage(UpgradeFailedPage)
}

func (i *Installer) ClearStatusPage() error {
	if err := os.Remove(path.Join(i.dataDir, StatusPageFile)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (i *Installer) writeStatusPage(page string) error {
	return copyFile(path.Join(i.appDir, "config", page), path.Join(i.dataDir, StatusPageFile))
}

func (i *Installer) RepairAttempts() int {
	data, err := os.ReadFile(path.Join(i.dataDir, RepairAttemptsFile))
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	return n
}

func (i *Installer) IncrementRepairAttempts() int {
	n := i.RepairAttempts() + 1
	if err := os.WriteFile(path.Join(i.dataDir, RepairAttemptsFile), []byte(strconv.Itoa(n)+"\n"), 0644); err != nil {
		i.logger.Error("cannot record repair attempt", zap.Error(err))
	}
	return n
}

func (i *Installer) ClearRepairAttempts() error {
	if err := os.Remove(path.Join(i.dataDir, RepairAttemptsFile)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (i *Installer) WaitForConfigureDone(timeout time.Duration) error {
	marker := i.ConfigureDoneMarkerPath()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			return nil
		}
		time.Sleep(5 * time.Second)
	}
	return fmt.Errorf("configure-done marker %s not present within %s", marker, timeout)
}

func (i *Installer) RunOccUpgrade() error {
	out, err := i.occ.Run("upgrade")
	if err == nil {
		return nil
	}
	for attempt := 0; attempt < MaxAppDisableAttempts; attempt++ {
		app := failingApp(out)
		if app == "" {
			i.logger.Error("upgrade failed and no app could be blamed", zap.Error(err))
			return err
		}
		i.logger.Info("app blocked the upgrade, disabling it and retrying", zap.String("app", app))
		if _, offErr := i.occ.Run("maintenance:mode", "--off"); offErr != nil {
			return err
		}
		if _, disErr := i.occ.Run("app:disable", app); disErr != nil {
			i.logger.Error("cannot disable app", zap.String("app", app), zap.Error(disErr))
			return err
		}
		i.recordDisabledApp(app)
		out, err = i.occ.Run("upgrade")
		if err == nil {
			i.logger.Info("upgrade completed with app disabled", zap.String("app", app))
			return nil
		}
	}
	return err
}

var appUpgradeStarted = regexp.MustCompile(`Updating <([^>]+)> \.\.\.`)
var appUpgradeFinished = regexp.MustCompile(`Updated <([^>]+)> to `)
var appSchemaChecked = regexp.MustCompile(`database schema for <([^>]+)> can be updated`)

func failingApp(out string) string {
	finished := map[string]bool{}
	for _, m := range appUpgradeFinished.FindAllStringSubmatch(out, -1) {
		finished[m[1]] = true
	}
	var started []string
	for _, re := range []*regexp.Regexp{appUpgradeStarted, appSchemaChecked} {
		for _, m := range re.FindAllStringSubmatch(out, -1) {
			started = append(started, m[1])
		}
	}
	for n := len(started) - 1; n >= 0; n-- {
		if !finished[started[n]] {
			return started[n]
		}
	}
	return ""
}

func (i *Installer) RunDisableBrokenApps() error {
	out, err := i.occ.Run("app:list")
	if err == nil {
		return nil
	}
	for attempt := 0; attempt < MaxAppDisableAttempts; attempt++ {
		app := brokenApp(out)
		if app == "" {
			i.logger.Error("apps fail to load and no app could be blamed", zap.Error(err))
			return err
		}
		i.logger.Info("app fails to load, disabling it", zap.String("app", app))
		if _, disErr := i.occ.Run("app:disable", app); disErr != nil {
			i.logger.Error("cannot disable app", zap.String("app", app), zap.Error(disErr))
			return err
		}
		i.recordDisabledApp(app)
		out, err = i.occ.Run("app:list")
		if err == nil {
			i.logger.Info("apps load again with app disabled", zap.String("app", app))
			return nil
		}
	}
	return err
}

var brokenAppPath = regexp.MustCompile(`/(?:extra-apps|apps)/([a-z0-9_]+)/(?:lib|appinfo)/`)

func brokenApp(out string) string {
	m := brokenAppPath.FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	return m[1]
}

func (i *Installer) recordDisabledApp(app string) {
	p := path.Join(i.dataDir, DisabledAppsFile)
	existing, _ := os.ReadFile(p)
	if strings.Contains(string(existing), app+"\n") {
		return
	}
	if err := os.WriteFile(p, append(existing, []byte(app+"\n")...), 0644); err != nil {
		i.logger.Error("cannot record disabled app", zap.String("app", app), zap.Error(err))
	}
}

func (i *Installer) DisabledApps() []string {
	data, err := os.ReadFile(path.Join(i.dataDir, DisabledAppsFile))
	if err != nil {
		return nil
	}
	var apps []string
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" {
			apps = append(apps, line)
		}
	}
	return apps
}

func (i *Installer) RunMaintenanceModeOff() error {
	_, err := i.occ.Run("maintenance:mode", "--off")
	return err
}

func (i *Installer) RunDbAddMissingIndices() error {
	_, err := i.occ.Run("db:add-missing-indices")
	return err
}

func (i *Installer) RunDbAddMissingColumns() error {
	_, err := i.occ.Run("db:add-missing-columns")
	return err
}

func (i *Installer) RunDbAddMissingPrimaryKeys() error {
	_, err := i.occ.Run("db:add-missing-primary-keys")
	return err
}

func (i *Installer) RunMigrateLegacyAdminLdapGroup() error {
	return i.database.Execute(DbName, "UPDATE oc_ldap_group_mapping SET owncloud_name='syncloud' WHERE owncloud_name='admin' AND ldap_dn ILIKE 'cn=syncloud,%';")
}

func (i *Installer) RunMaintenanceRepair() error {
	_, err := i.occ.Run("maintenance:repair", "--include-expensive", "-n")
	return err
}

func (i *Installer) RunGroupList() error {
	_, err := i.occ.Run("group:list")
	return err
}

func (i *Installer) RunLdapPromoteSyncloud() error {
	_, err := i.occ.Run("ldap:promote-group", "syncloud", "-y")
	if err == nil {
		return nil
	}
	i.logger.Info("ldap promote failed, forcing maintenance mode off and retrying", zap.Error(err))
	if _, offErr := i.occ.Run("maintenance:mode", "--off"); offErr != nil {
		return err
	}
	_, err = i.occ.Run("ldap:promote-group", "syncloud", "-y")
	return err
}

func (i *Installer) RunLdapSetEmailAttribute() error {
	_, err := i.occ.Run("ldap:set-config", "s01", "ldapEmailAttribute", "mail")
	return err
}

// occ hides app-provided commands (ldap:*) until the schema matches the code,
// so anything in that namespace has to wait for RunOccUpgrade.
func (i *Installer) NeedsDbUpgrade() bool {
	out, err := i.occ.Run("status")
	if err != nil {
		i.logger.Info("occ status failed, assuming a db upgrade is pending", zap.Error(err))
		return true
	}
	return strings.Contains(out, "needsDbUpgrade: true")
}

func (i *Installer) StorageChange() error {
	storageDir, err := i.platformClient.InitStorage(App, UserName)
	if err != nil {
		return err
	}
	if err := i.prepareStorage(storageDir); err != nil {
		return err
	}
	instanceId, err := generateInstanceId()
	if err != nil {
		return err
	}
	if _, err := i.occ.Run("config:system:set", "instanceid", "--value="+instanceId); err != nil {
		return err
	}
	if _, err := i.executor.Run("systemctl", "restart", "snap."+App+".php-fpm.service"); err != nil {
		return err
	}
	_, err = i.executor.Run("systemctl", "restart", "snap."+App+".nginx.service")
	return err
}

func (i *Installer) AccessChange() error {
	domain, err := i.platformClient.GetAppDomainName(App)
	if err != nil {
		return err
	}
	out, err := exec.Command("hostname", "-I").Output()
	if err != nil {
		return err
	}
	localIP := strings.Fields(string(out))
	if len(localIP) == 0 {
		localIP = []string{""}
	}
	if err := i.ocConfig.SetValue("trusted_domains", "localhost", localIP[0], domain); err != nil {
		return err
	}
	if err := i.ocConfig.SetValue("trusted_proxies", "127.0.0.1", localIP[0]); err != nil {
		return err
	}
	return i.ocConfig.SetValue("overwrite.cli.url", "https://"+domain)
}

func (i *Installer) BackupPreStop() error {
	return i.PreRefresh()
}

func (i *Installer) RestorePreStart() error {
	return i.PostRefresh()
}

func (i *Installer) RestorePostStart() error {
	return i.Configure()
}

func (i *Installer) installed() bool {
	data, err := os.ReadFile(i.ncConfigFile)
	if err != nil {
		return false
	}
	return strings.Contains(string(data), "installed")
}

func (i *Installer) upgrade(storageDir string) (bool, error) {
	i.logger.Info("upgrade: restoring database from dump")
	if err := i.database.Restore(); err != nil {
		return false, err
	}
	i.logger.Info("upgrade: database restore done, preparing storage")
	if err := i.prepareStorage(storageDir); err != nil {
		return false, err
	}
	dbUpgradePending := i.NeedsDbUpgrade()
	i.logger.Info("upgrade: checked schema", zap.Bool("dbUpgradePending", dbUpgradePending))
	i.logger.Info("upgrade: legacy admin->syncloud ldap mapping fix")
	if err := i.RunMigrateLegacyAdminLdapGroup(); err != nil {
		return false, err
	}
	if dbUpgradePending {
		i.logger.Info("upgrade: db schema behind code, handing ldap steps to repair-service")
		if err := i.MarkLdapDeferred(); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := i.ClearLdapDeferred(); err != nil {
		return false, err
	}
	i.logger.Info("upgrade: forcing ldap getGroups via group:list")
	if err := i.RunGroupList(); err != nil {
		return false, err
	}
	i.logger.Info("upgrade: promoting syncloud ldap group")
	if err := i.RunLdapPromoteSyncloud(); err != nil {
		return false, err
	}
	i.logger.Info("upgrade: done (heavy occ steps deferred to repair-service)")
	return false, nil
}

func (i *Installer) initialize(storageDir string) error {
	i.logger.Info("initialize: preparing storage")
	if err := i.prepareStorage(storageDir); err != nil {
		return err
	}

	i.logger.Info("initialize: creating database + user")
	if err := i.database.Execute("postgres", fmt.Sprintf("ALTER USER %s WITH PASSWORD '%s';", DbUser, DbPassword)); err != nil {
		return err
	}
	if err := i.database.Execute("postgres", fmt.Sprintf("CREATE DATABASE nextcloud OWNER %s TEMPLATE template0 ENCODING 'UTF8';", DbUser)); err != nil {
		return err
	}
	if err := i.database.Execute("postgres", fmt.Sprintf("GRANT CREATE ON SCHEMA public TO %s;", DbUser)); err != nil {
		return err
	}

	realStorage, err := filepath.EvalSymlinks(storageDir)
	if err != nil {
		realStorage = storageDir
	}
	installUser := "installer-" + uuid.New().String()
	installPass := uuid.New().String()
	if _, err := i.occ.Run(
		"maintenance:install",
		"--database", "pgsql",
		"--database-host", fmt.Sprintf("%s:%d", i.database.DatabaseDir(), PsqlPort),
		"--database-name", "nextcloud",
		"--database-user", DbUser,
		"--database-pass", DbPassword,
		"--admin-user", installUser,
		"--admin-pass", installPass,
		"--data-dir", realStorage,
	); err != nil {
		return err
	}

	if _, err := i.occ.Run("app:enable", "user_ldap"); err != nil {
		return err
	}
	if _, err := i.occ.Run("ldap:create-empty-config"); err != nil {
		return err
	}

	ldapSets := [][]string{
		{"ldapHost", "ldap://localhost"},
		{"ldapPort", "389"},
		{"ldapAgentName", "cn=admin,dc=syncloud,dc=org"},
		{"ldapBase", "dc=syncloud,dc=org"},
		{"ldapAgentPassword", "syncloud"},
		{"hasMemberOfFilterSupport", "0"},
		{"ldapLoginFilter", "(&(|(objectclass=inetOrgPerson))(cn=%uid))"},
		{"ldapUserFilter", "(|(objectclass=inetOrgPerson))"},
		{"ldapUserFilterObjectclass", "inetOrgPerson"},
		{"ldapBaseUsers", "ou=users,dc=syncloud,dc=org"},
		{"ldapUserDisplayName", "cn"},
		{"ldapExpertUsernameAttr", "cn"},
		{"ldapGroupFilterObjectclass", "posixGroup"},
		{"ldapGroupDisplayName", "cn"},
		{"ldapBaseGroups", "ou=groups,dc=syncloud,dc=org"},
		{"ldapGroupFilter", "(&(|(objectclass=posixGroup)))"},
		{"ldapGroupMemberAssocAttr", "memberUid"},
		{"ldapTLS", "0"},
		{"turnOffCertCheck", "1"},
		{"ldapConfigurationActive", "1"},
	}
	for _, kv := range ldapSets {
		if _, err := i.occ.Run("ldap:set-config", "s01", kv[0], kv[1]); err != nil {
			return err
		}
	}

	i.logger.Info("initialize: db:convert-filecache-bigint")
	if _, err := i.occ.Run("db:convert-filecache-bigint"); err != nil {
		return err
	}

	i.logger.Info("initialize: running first cron tick (scans existing data dir)")
	if err := i.cron.Run(); err != nil {
		return err
	}

	i.logger.Info("initialize: group:list (forces ldap getGroups)")
	if _, err := i.occ.Run("group:list"); err != nil {
		return err
	}
	i.logger.Info("initialize: deleting bootstrap installer user")
	if _, err := i.occ.Run("user:delete", installUser); err != nil {
		return err
	}
	i.logger.Info("initialize: db:add-missing-indices")
	if _, err := i.occ.Run("db:add-missing-indices"); err != nil {
		return err
	}
	i.logger.Info("initialize: promoting syncloud ldap group")
	if _, err := i.occ.Run("ldap:promote-group", "syncloud", "-y"); err != nil {
		return err
	}
	i.logger.Info("initialize: done")
	return nil
}

func (i *Installer) prepareStorage(storageDir string) error {
	i.logger.Info("prepareStorage: touch .ncdata + chmod storageDir", zap.String("dir", storageDir))
	ncdata := path.Join(storageDir, ".ncdata")
	if f, err := os.OpenFile(ncdata, os.O_CREATE|os.O_WRONLY, 0644); err != nil {
		return err
	} else {
		f.Close()
	}
	if err := chownFile(ncdata, UserName); err != nil {
		return err
	}
	if err := os.Chmod(storageDir, 0777); err != nil {
		return err
	}
	tmpDir := path.Join(storageDir, "tmp")
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		return err
	}
	i.logger.Info("prepareStorage: recursive chown tmp (may be slow on big dirs)", zap.String("tmp", tmpDir))
	if err := linux.Chown(tmpDir, UserName); err != nil {
		return err
	}
	i.logger.Info("prepareStorage: chown tmp done, fixing datadirectory in config.php")
	realStorage, err := filepath.EvalSymlinks(storageDir)
	if err != nil {
		realStorage = storageDir
	}
	if err := i.fixDataDirectory(realStorage); err != nil {
		return err
	}
	i.logger.Info("prepareStorage: done")
	return nil
}

func (i *Installer) fixDataDirectory(dir string) error {
	content, err := os.ReadFile(i.ncConfigFile)
	if err != nil {
		return err
	}
	pattern := regexp.MustCompile(`'datadirectory'\s*=>\s*'.*?'`)
	updated := pattern.ReplaceAllString(string(content), fmt.Sprintf("'datadirectory' => '%s'", dir))
	if err := os.WriteFile(i.ncConfigFile, []byte(updated), 0644); err != nil {
		return err
	}
	return i.fixConfigPermission()
}

func (i *Installer) migrateNextcloudConfig() error {
	if _, err := os.Stat(i.ncConfigFile); err == nil {
		return nil
	}
	old := path.Join(i.commonDir, "nextcloud", "config", "config.php")
	if _, err := os.Stat(old); err != nil {
		return nil
	}
	if err := copyFile(old, i.ncConfigFile); err != nil {
		return err
	}
	return i.fixConfigPermission()
}

func (i *Installer) fixVersionSpecificDbHost() error {
	content, err := os.ReadFile(i.ncConfigFile)
	if err != nil {
		return err
	}
	pattern := regexp.MustCompile(`'dbhost'\s*=>\s*'.*?'`)
	updated := pattern.ReplaceAllString(string(content), fmt.Sprintf("'dbhost' => '%s'", i.database.DatabaseHost()))
	if err := os.WriteFile(i.ncConfigFile, []byte(updated), 0644); err != nil {
		return err
	}
	return i.fixConfigPermission()
}

func (i *Installer) migrateLegacyDbUser() error {
	content, err := os.ReadFile(i.ncConfigFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	canonical := fmt.Sprintf("'dbuser' => '%s'", DbUser)
	if strings.Contains(string(content), canonical) {
		return nil
	}
	i.logger.Warn("rewriting legacy dbuser/dbpassword in config.php to canonical values",
		zap.String("path", i.ncConfigFile))
	userPattern := regexp.MustCompile(`'dbuser'\s*=>\s*'.*?'`)
	updated := userPattern.ReplaceAll(content, []byte(canonical))
	passPattern := regexp.MustCompile(`'dbpassword'\s*=>\s*'.*?'`)
	updated = passPattern.ReplaceAll(updated, []byte(fmt.Sprintf("'dbpassword' => '%s'", DbPassword)))
	if err := os.WriteFile(i.ncConfigFile, updated, 0644); err != nil {
		return err
	}
	return i.fixConfigPermission()
}

func (i *Installer) fixConfigPermission() error {
	return chownFile(i.ncConfigFile, UserName)
}

func chownFile(path, username string) error {
	cmd := exec.Command("chown", fmt.Sprintf("%s:%s", username, username), path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("chown %s: %w: %s", path, err, string(out))
	}
	return nil
}

func (i *Installer) fixPermissions() error {
	if err := linux.Chown(i.commonDir, UserName); err != nil {
		return err
	}
	return linux.Chown(i.dataDir, UserName)
}
