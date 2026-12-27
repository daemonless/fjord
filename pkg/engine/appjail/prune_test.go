package appjail

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
)

func TestImageRowCountsDanglingAsReclaimable(t *testing.T) {
	row := imageRow([]buildahImage{
		{ID: "a", Names: []string{"ghcr.io/daemonless/navidrome:latest"}, Size: "300 MB"},
		{ID: "b", Size: "100 MB"},
		{ID: "c", Size: "100 MB"},
	})
	if row.Total != 3 || row.Active != 1 {
		t.Fatalf("total/active = %d/%d, want 3/1", row.Total, row.Active)
	}
	if row.RawReclaimable != 200_000_000 || row.Reclaimable != "200.0MB (40%)" {
		t.Fatalf("reclaimable = %d %q", row.RawReclaimable, row.Reclaimable)
	}
	if row.Size != "500.0MB" {
		t.Fatalf("size = %q", row.Size)
	}
}

func TestParseHumanBytes(t *testing.T) {
	for in, want := range map[string]int64{"730 MB": 730_000_000, "1.2GB": 1_200_000_000, "512 B": 512, "3.5 GiB": 3_758_096_384, "": 0, "lots": 0} {
		if got := parseHumanBytes(in); got != want {
			t.Errorf("parseHumanBytes(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	for in, want := range map[int64]string{0: "0B", 999: "999B", 1500: "1.5kB", 2_500_000_000: "2.5GB"} {
		if got := engine.HumanBytes(in); got != want {
			t.Errorf("engine.HumanBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestDiskUsageSurfacesBuildahStderr(t *testing.T) {
	binDir := t.TempDir()
	script := "#!/bin/sh\necho 'time=\"2026-12-26T11:10:15-05:00\" level=warning msg=\"Found incomplete layer, deleting it\"' >&2\necho 'Error: storage lock is currently held' >&2\nexit 125\n"
	if err := os.WriteFile(filepath.Join(binDir, "buildah"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	b := &Backend{}
	_, err := b.DiskUsage(context.Background())
	if err == nil {
		t.Fatal("expected error when buildah exits 125")
	}
	if !strings.Contains(err.Error(), "Error: storage lock is currently held") {
		t.Fatalf("expected Error line in error, got %q", err.Error())
	}
	if strings.Contains(err.Error(), "level=warning") {
		t.Fatalf("should skip warning line when an Error line exists, got %q", err.Error())
	}
}

func TestPruneBuildProtectsCustomNamedAppJailContainers(t *testing.T) {
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "calls.log")
	writeFake := func(name, script string) {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFake("buildah", `#!/bin/sh
if [ "$1" = "images" ]; then
  printf '[]\n'
  exit 0
fi
if [ "$1" = "containers" ]; then
  printf '[{"id":"id-custom","containername":"custom-jail-working-container"},{"id":"id-std","containername":"appjail-web"},{"id":"id-work","containername":"tmp-working-container"},{"id":"id-other","containername":"manual"}]\n'
  exit 0
fi
printf 'buildah %s\n' "$*" >> '`+logFile+`'
exit 0
`)
	writeFake("appjail", `#!/bin/sh
if [ "$1" = "jail" ] && [ "$2" = "list" ]; then
  printf 'web\t1\n'
  printf 'adopted\t1\n'
  exit 0
fi
if [ "$1" = "oci" ] && [ "$2" = "get-container-name" ] && [ "$3" = "web" ]; then
  printf 'appjail-web\n'
  exit 0
fi
if [ "$1" = "oci" ] && [ "$2" = "get-container-name" ] && [ "$3" = "adopted" ]; then
  printf 'custom-jail-working-container\n'
  exit 0
fi
exit 0
`)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	b := &Backend{}
	if _, err := b.Prune(context.Background(), engine.PruneOptions{Build: true}); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	raw, _ := os.ReadFile(logFile)
	calls := string(raw)
	if strings.Contains(calls, "id-custom") || strings.Contains(calls, "id-std") || strings.Contains(calls, "id-other") {
		t.Fatalf("must preserve custom/standard jail containers and non-working containers:\n%s", calls)
	}
	if !strings.Contains(calls, "buildah rm id-work") {
		t.Fatalf("expected buildah rm id-work:\n%s", calls)
	}
}

func TestHostMountsReadsAppJailFstab(t *testing.T) {
	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "jail" ] && [ "$2" = "list" ]; then
  printf 'web\ndb\n'
  exit 0
fi
if [ "$1" = "fstab" ] && [ "$2" = "jail" ] && [ "$3" = "web" ]; then
  printf '/containers/web/config\ndevfs\n'
  exit 0
fi
if [ "$1" = "fstab" ] && [ "$2" = "jail" ] && [ "$3" = "db" ]; then
  printf '/containers/db/data/\n'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	var b engine.Backend = &Backend{}
	ml, ok := b.(engine.MountLister)
	if !ok {
		t.Fatal("appjail.Backend must implement engine.MountLister")
	}
	mounts, err := ml.HostMounts(context.Background())
	if err != nil {
		t.Fatalf("HostMounts: %v", err)
	}
	if len(mounts) != 2 || mounts[0] != "/containers/web/config" || mounts[1] != "/containers/db/data" {
		t.Fatalf("unexpected mounts: %v", mounts)
	}
}
