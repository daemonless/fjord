package catalog

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCacheBases(t *testing.T) {
	dir := t.TempDir()
	// Local seed catalog with both FreeBSD and Linux bases plus a duplicate repo.
	seed := `{
		"os": ["freebsd"],
		"bases": [
			{"id": "base-rcd", "name": "base-rcd", "group": "Daemonless", "repo": "ghcr.io/daemonless/base-rcd", "default_tag": "15", "tags": ["15", "15-latest", "latest"]},
			{"id": "dup", "name": "dup", "repo": "ghcr.io/daemonless/base-rcd"},
			{"id": "debian", "name": "Debian", "group": "Linux", "repo": "docker.io/library/debian", "os": ["linux"], "default_tag": "stable-slim", "tags": ["stable-slim", "13", "12"], "keep_alive": true}
		]
	}`
	if err := os.WriteFile(filepath.Join(dir, "catalog.json"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	c := New(dir, nil)

	// FreeBSD-only filter: inherits doc.OS=["freebsd"] for base-rcd, skips debian, deduplicates dup.
	fb := c.Bases(func(osList []string) bool {
		for _, o := range osList {
			if o == "freebsd" {
				return true
			}
		}
		return false
	})
	if len(fb) != 1 || fb[0].ID != "base-rcd" || len(fb[0].OS) != 1 || fb[0].OS[0] != "freebsd" {
		t.Fatalf("freebsd Bases() = %+v, want [base-rcd]", fb)
	}

	// Nil filter returns both unique bases in catalog order with pre-baked tags.
	all := c.Bases(nil)
	if len(all) != 2 || all[0].ID != "base-rcd" || all[1].ID != "debian" || !all[1].KeepAlive {
		t.Fatalf("all Bases() = %+v, want [base-rcd debian]", all)
	}
	if len(all[0].Tags) != 3 || all[0].Tags[0] != "15" {
		t.Fatalf("base-rcd Tags = %v, want [15 15-latest latest]", all[0].Tags)
	}
	if got := c.BaseCount(LocalID); got != 3 {
		t.Fatalf("BaseCount(LocalID) = %d, want 3", got)
	}
}

func TestCacheBasesConfiguredSourcesWinOverLocalSeed(t *testing.T) {
	dir := t.TempDir()
	// Stale local seed has an older tag list for base-rcd plus a seed-only repo.
	seed := `{
		"os": ["freebsd"],
		"bases": [
			{"id": "base-rcd", "name": "Stale Seed", "repo": "ghcr.io/daemonless/base-rcd", "default_tag": "14", "tags": ["14"]},
			{"id": "seed-only", "name": "Seed Only", "repo": "ghcr.io/example/seed-only", "default_tag": "1", "tags": ["1"]}
		]
	}`
	if err := os.WriteFile(filepath.Join(dir, "catalog.json"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	// Enabled configured source has fresher tags for base-rcd.
	freshDir := filepath.Join(dir, "bases-freebsd")
	if err := os.MkdirAll(freshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fresh := `{
		"kind": "bases",
		"os": ["freebsd"],
		"bases": [
			{"id": "base-rcd", "name": "Fresh Source", "repo": "ghcr.io/daemonless/base-rcd", "default_tag": "15", "tags": ["15", "15-pkg"]}
		]
	}`
	if err := os.WriteFile(filepath.Join(freshDir, "catalog.json"), []byte(fresh), 0o644); err != nil {
		t.Fatal(err)
	}

	// Disabled source must be ignored even if listed first.
	disabledDir := filepath.Join(dir, "disabled-bases")
	if err := os.MkdirAll(disabledDir, 0o755); err != nil {
		t.Fatal(err)
	}
	disabled := `{
		"kind": "bases",
		"bases": [
			{"id": "base-rcd", "name": "Disabled Source", "repo": "ghcr.io/daemonless/base-rcd", "default_tag": "99", "tags": ["99"]}
		]
	}`
	if err := os.WriteFile(filepath.Join(disabledDir, "catalog.json"), []byte(disabled), 0o644); err != nil {
		t.Fatal(err)
	}

	c := New(dir, []Source{
		{ID: "disabled-bases", Name: "Disabled", Disabled: true},
		{ID: "bases-freebsd", Name: "FreeBSD Bases"},
	})
	got := c.Bases(nil)
	if len(got) != 2 {
		t.Fatalf("Bases() len = %d (%+v), want 2", len(got), got)
	}
	if got[0].Name != "Fresh Source" || got[0].Catalog != "bases-freebsd" || got[0].DefaultTag != "15" {
		t.Fatalf("Bases()[0] = %+v, want Fresh Source from bases-freebsd", got[0])
	}
	if got[1].ID != "seed-only" || got[1].Catalog != LocalID {
		t.Fatalf("Bases()[1] = %+v, want seed-only from local", got[1])
	}
}
