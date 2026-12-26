package dataset

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const stockFreeBSDZFS = "" +
	"zroot\tnone\ton\tno\n" +
	"zroot/ROOT\tnone\ton\tno\n" +
	"zroot/ROOT/default\t/\tnoauto\tyes\n" +
	"zroot/home\t/home\ton\tyes\n" +
	"zroot/tmp\t/tmp\ton\tyes\n" +
	"zroot/usr\t/usr\toff\tno\n" +
	"zroot/var\t/var\toff\tno\n" +
	"zroot/var/log\t/var/log\ton\tyes\n"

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
		"list -H -o name,mountpoint,canmount,mounted -t filesystem": stockFreeBSDZFS,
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
		"zroot/containers\t/containers\ton\tyes\n" +
		"tank\t/mnt/tank\ton\tyes\n"
	(&fake{answers: map[string]string{
		"list -H -o name,mountpoint,canmount,mounted -t filesystem": zfsOut,
	}}).install(t)
	stubEmptyDirs(t)

	// Already mounted dedicated dataset is recognized idempotently.
	already := PlanLocation(context.Background(), "/containers/")
	if !already.AlreadyDataset || already.Dataset != "zroot/containers" {
		t.Fatalf("PlanLocation(/containers/) = %+v, want AlreadyDataset zroot/containers", already)
	}

	// Child of a secondary pool mounted at /mnt/tank resolves to tank/apps.
	sec := PlanLocation(context.Background(), "/mnt/tank/apps")
	if !sec.Creatable || sec.Dataset != "tank/apps" || sec.Pool != "tank" || !sec.PoolLocked {
		t.Fatalf("PlanLocation(/mnt/tank/apps) = %+v, want Creatable tank/apps (PoolLocked)", sec)
	}

	// Top-level path /apps can target a chosen secondary pool (even if tank had mountpoint=none).
	topTank := PlanLocationInPool(context.Background(), "/apps", "tank")
	if !topTank.Creatable || topTank.Dataset != "tank/apps" || topTank.Pool != "tank" || topTank.PoolLocked {
		t.Fatalf("PlanLocationInPool(/apps, tank) = %+v, want Creatable tank/apps", topTank)
	}

	// Unknown pool name is rejected cleanly.
	badPool := PlanLocationInPool(context.Background(), "/apps", "nonexistent")
	if badPool.Creatable || !strings.Contains(badPool.Reason, "not found") {
		t.Fatalf("PlanLocationInPool(/apps, nonexistent) = %+v, want not-found rejection", badPool)
	}

	// ListPools returns both top-level pools in order.
	pools := ListPools(context.Background())
	if len(pools) != 2 || pools[0].Name != "zroot" || pools[1].Name != "tank" || pools[1].Mountpoint != "/mnt/tank" {
		t.Fatalf("ListPools = %+v, want [zroot, tank]", pools)
	}
}

func TestPlanLocationNonEmptyUsesCanmountOffAndRejectsCollision(t *testing.T) {
	zfsOut := stockFreeBSDZFS +
		"zroot/apps\t/elsewhere\ton\tyes\n" +
		"zroot/existing-parent\t/existing-parent\toff\tno\n"
	f := &fake{answers: map[string]string{
		"list -H -o name,mountpoint,canmount,mounted -t filesystem": zfsOut,
	}}
	f.install(t)
	stubEmptyDirs(t, "/containers")

	// Non-empty /containers is creatable via canmount=off so existing folders stay visible.
	nonEmpty := PlanLocation(context.Background(), "/containers")
	if !nonEmpty.Creatable || !nonEmpty.KeepExistingDir || nonEmpty.Dataset != "zroot/containers" {
		t.Fatalf("expected non-empty KeepExistingDir Creatable plan, got %+v", nonEmpty)
	}
	ds, err := CreateLocationInPool(context.Background(), "/containers", "")
	if err != nil || ds != "zroot/containers" {
		t.Fatalf("CreateLocationInPool non-empty = %q, %v", ds, err)
	}
	wantCmd := "create -o canmount=off -o mountpoint=/containers zroot/containers"
	found := false
	for _, cmd := range f.ran {
		if cmd == wantCmd {
			found = true
		}
	}
	if !found {
		t.Fatalf("did not run %q; ran %v", wantCmd, f.ran)
	}

	// An existing canmount=off parent location dataset is recognized as AlreadyDataset and by LocationDatasetAt.
	parentPlan := PlanLocation(context.Background(), "/existing-parent")
	if !parentPlan.AlreadyDataset || parentPlan.Dataset != "zroot/existing-parent" {
		t.Fatalf("expected canmount=off parent to be AlreadyDataset, got %+v", parentPlan)
	}
	if gotDS, ok := LocationDatasetAt(context.Background(), "/existing-parent"); !ok || gotDS != "zroot/existing-parent" {
		t.Fatalf("LocationDatasetAt(/existing-parent) = %q, %v", gotDS, ok)
	}
	if gotAt, ok := At(context.Background(), "/existing-parent"); ok {
		t.Fatalf("At(/existing-parent) must remain false for canmount=off, got %q", gotAt)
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
		"list -H -o name,mountpoint,canmount,mounted -t filesystem": stockFreeBSDZFS,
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

func TestAtMountpointAndPlanLocationRejectUnmountedDatasets(t *testing.T) {
	zfsOut := stockFreeBSDZFS +
		"zroot/containers\t/containers\tnoauto\tno\n" +
		"tank\t/mnt/tank\tnoauto\tno\n"
	(&fake{answers: map[string]string{
		"list -H -o name,mountpoint,canmount,mounted -t filesystem":             zfsOut,
		"list -H -o mountpoint,canmount,mounted -t filesystem zroot/containers": "/containers\tnoauto\tno\n",
	}}).install(t)
	stubEmptyDirs(t)

	// Unmounted noauto / locked encrypted dataset at /containers must NOT be
	// treated as mounted by At or Mountpoint (which would write into /).
	if ds, ok := At(context.Background(), "/containers"); ok {
		t.Fatalf("At(/containers) matched unmounted dataset %q", ds)
	}
	if mp := Mountpoint(context.Background(), "zroot/containers"); mp != "" {
		t.Fatalf("Mountpoint(zroot/containers) = %q, want empty while unmounted", mp)
	}

	// PlanLocation must report neither AlreadyDataset nor Creatable when a
	// dataset configured at /containers is currently unmounted.
	p := PlanLocation(context.Background(), "/containers")
	if p.AlreadyDataset || p.Creatable || !strings.Contains(p.Reason, "not mounted") {
		t.Fatalf("PlanLocation(/containers) on unmounted dataset = %+v, want not-mounted rejection", p)
	}

	// A child path inside an unmounted parent pool must also be rejected rather
	// than falling through to / or creating under an unmounted parent.
	sub := PlanLocation(context.Background(), "/mnt/tank/apps")
	if sub.AlreadyDataset || sub.Creatable || !strings.Contains(sub.Reason, "parent ZFS dataset tank at /mnt/tank is not mounted") {
		t.Fatalf("PlanLocation(/mnt/tank/apps) on unmounted parent = %+v, want unmounted-parent rejection", sub)
	}
}
