package installer

import (
	"regexp"
	"testing"
)

func TestGeneratedInstanceIdHasNextcloudFormat(t *testing.T) {
	format := regexp.MustCompile(`^oc[a-z0-9]{10}$`)
	first, err := generateInstanceId()
	if err != nil {
		t.Fatal(err)
	}
	second, err := generateInstanceId()
	if err != nil {
		t.Fatal(err)
	}
	if !format.MatchString(first) || !format.MatchString(second) {
		t.Fatalf("unexpected format: %s %s", first, second)
	}
	if first == second {
		t.Fatalf("ids repeat: %s", first)
	}
}
