package timezone

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValid(t *testing.T) {
	for _, good := range []string{"UTC", "America/New_York", "Europe/London", "Asia/Tokyo"} {
		if !Valid(good) {
			t.Errorf("Valid(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"", "Local", "../etc/passwd", "Not/A_Real_Zone", "America/New York", "/UTC"} {
		if Valid(bad) {
			t.Errorf("Valid(%q) = true, want false", bad)
		}
	}
}

func TestEffective(t *testing.T) {
	if got := Effective("America/Chicago", "America/New_York"); got != "America/Chicago" {
		t.Fatalf("got %q, want America/Chicago", got)
	}
	if got := Effective("", "America/New_York"); got != "America/New_York" {
		t.Fatalf("got %q, want America/New_York", got)
	}
	if got := Effective("Not/AZone", "America/New_York"); got != "America/New_York" {
		t.Fatalf("got %q, want America/New_York", got)
	}
	if got := Effective("", ""); got != "UTC" {
		t.Fatalf("got %q, want UTC", got)
	}
}

func TestDetectHost(t *testing.T) {
	root := t.TempDir()
	if got := detectHost(root); got != "" {
		t.Fatalf("empty root: got %q, want empty", got)
	}

	// Symlink /etc/localtime fallback
	etc := filepath.Join(root, "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/share/zoneinfo/Europe/Berlin", filepath.Join(etc, "localtime")); err != nil {
		t.Fatal(err)
	}
	if got := detectHost(root); got != "Europe/Berlin" {
		t.Fatalf("symlink: got %q, want Europe/Berlin", got)
	}

	// /etc/timezone takes precedence over symlink
	if err := os.WriteFile(filepath.Join(etc, "timezone"), []byte("America/Denver\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := detectHost(root); got != "America/Denver" {
		t.Fatalf("/etc/timezone: got %q, want America/Denver", got)
	}

	// /var/db/zoneinfo takes precedence over /etc/timezone
	vardb := filepath.Join(root, "var", "db")
	if err := os.MkdirAll(vardb, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vardb, "zoneinfo"), []byte("America/New_York\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := detectHost(root); got != "America/New_York" {
		t.Fatalf("/var/db/zoneinfo: got %q, want America/New_York", got)
	}
}
