package dataset

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const stockFreeBSDZFS = "" +
	"zroot\tnone\ton\n" +
	"zroot/ROOT\tnone\ton\n" +
	"zroot/ROOT/default\t/\tnoauto\n" +
	"zroot/home\t/home\ton\n" +
	"zroot/tmp\t/tmp\ton\n" +
	"zroot/usr\t/usr\toff\n" +
	"zroot/var\t/var\toff\n" +
	"zroot/var/log\t/var/log\ton\n"

func stubEmptyDirs(t *testing.T, nonEmpty ...string) {
	t.Helper()
	busy := map[string]bool{}
	for _, p := range nonEmpty {
		busy[p] = true
	}
	old := checkMountDir
	checkMountDir = func(dir string) string {
		if busy[dir] {
			return dir + " already has files in it"
		}
		return ""
	}
	t.Cleanup(func() { checkMountDir = old })
}

func TestPlanLocationStockFreeBSDZFS(t *testing.T) {
	(&fake{answers: map[string]string{
		"list -H -o name,mountpoint,canmount -t filesystem": stockFreeBSDZFS,
	}}).install(t)
	stubEmptyDirs(t)

	// /containers on a stock FreeBSD ZFS host resolves to zroot/containers.
	p := PlanLocation(context.Background(), "/containers")
	if !p.Creatable || p.AlreadyDataset || p.Dataset != "zroot/containers" {
		t.Fatalf("PlanLocation(/containers) = %+v, want Creatable zroot/containers", p)
	}

	// /var/db/fjord/containers sits multi-level on zroot/ROOT/default (zroot/var has canmount=off),
	// so it must not pretend to be creatable in place.
	vdb := PlanLocation(context.Background(), "/var/db/fjord/containers")
	if vdb.Creatable || vdb.AlreadyDataset {
		t.Fatalf("PlanLocation(/var/db/fjord/containers) = %+v, want not creatable", vdb)
	}
}

func TestPlanLocationSecondaryPoolAndAlreadyMounted(t *testing.T) {
	zfsOut := stockFreeBSDZFS +
		"zroot/containers\t/containers\ton\n" +
		"tank\t/mnt/tank\ton\n"
	(&fake{answers: map[string]string{
		"list -H -o name,mountpoint,canmount -t filesystem": zfsOut,
	}}).install(t)
	stubEmptyDirs(t)

	// Already mounted dedicated dataset is recognized idempotently.
	already := PlanLocation(context.Background(), "/containers/")
	if !already.AlreadyDataset || already.Dataset != "zroot/containers" {
		t.Fatalf("PlanLocation(/containers/) = %+v, want AlreadyDataset zroot/containers", already)
	}

	// Child of a secondary pool mounted at /mnt/tank resolves to tank/apps.
	sec := PlanLocation(context.Background(), "/mnt/tank/apps")
	if !sec.Creatable || sec.Dataset != "tank/apps" {
		t.Fatalf("PlanLocation(/mnt/tank/apps) = %+v, want Creatable tank/apps", sec)
	}
}

func TestPlanLocationRefusesNonEmptyAndExistingDatasetCollision(t *testing.T) {
	zfsOut := stockFreeBSDZFS + "zroot/apps\t/elsewhere\ton\n"
	(&fake{answers: map[string]string{
		"list -H -o name,mountpoint,canmount -t filesystem": zfsOut,
	}}).install(t)
	stubEmptyDirs(t, "/containers")

	nonEmpty := PlanLocation(context.Background(), "/containers")
	if nonEmpty.Creatable || !strings.Contains(nonEmpty.Reason, "already has files") {
		t.Fatalf("expected non-empty rejection, got %+v", nonEmpty)
	}

	collision := PlanLocation(context.Background(), "/apps")
	if collision.Creatable || !strings.Contains(collision.Reason, "zroot/apps already exists") {
		t.Fatalf("expected dataset collision rejection, got %+v", collision)
	}
}

func TestDefaultCheckMountDirRealFilesystem(t *testing.T) {
	tmp := t.TempDir()

	// Non-existent child folder is fine.
	if why := defaultCheckMountDir(filepath.Join(tmp, "missing")); why != "" {
		t.Fatalf("missing dir rejected: %q", why)
	}

	// Empty existing folder is fine.
	empty := filepath.Join(tmp, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if why := defaultCheckMountDir(empty); why != "" {
		t.Fatalf("empty dir rejected: %q", why)
	}

	// Non-empty folder is rejected so ZFS never mounts over existing data.
	nonEmpty := filepath.Join(tmp, "nonempty")
	if err := os.Mkdir(nonEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if why := defaultCheckMountDir(nonEmpty); !strings.Contains(why, "already has files") {
		t.Fatalf("non-empty dir reason = %q, want 'already has files'", why)
	}

	// Regular file is rejected.
	file := filepath.Join(tmp, "regular")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if why := defaultCheckMountDir(file); !strings.Contains(why, "not a folder") {
		t.Fatalf("regular file reason = %q, want 'not a folder'", why)
	}
}

func TestCreateLocationRunsZFSCreateWithoutStackTag(t *testing.T) {
	f := &fake{answers: map[string]string{
		"list -H -o name,mountpoint,canmount -t filesystem": stockFreeBSDZFS,
	}}
	f.install(t)
	stubEmptyDirs(t)

	ds, err := CreateLocation(context.Background(), "/containers")
	if err != nil || ds != "zroot/containers" {
		t.Fatalf("CreateLocation = %q, %v", ds, err)
	}
	wantCmd := "create -o mountpoint=/containers zroot/containers"
	found := false
	for _, cmd := range f.ran {
		if cmd == wantCmd {
			found = true
		}
		if strings.Contains(cmd, Tag+"=") {
			t.Fatalf("root location dataset must never carry %s tag: %q", Tag, cmd)
		}
	}
	if !found {
		t.Fatalf("did not run %q; ran %v", wantCmd, f.ran)
	}
}
