package dataset

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fake answers zfs commands from a table and records what ran.
type fake struct {
	answers map[string]string
	ran     []string
}

func (f *fake) install(t *testing.T) {
	old := run
	run = func(_ context.Context, args ...string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		f.ran = append(f.ran, cmd)
		var bestPrefix, bestOut string
		matched := false
		for prefix, out := range f.answers {
			if strings.HasPrefix(cmd, prefix) && (!matched || len(prefix) > len(bestPrefix)) {
				bestPrefix, bestOut, matched = prefix, out, true
			}
		}
		if matched {
			if strings.HasPrefix(bestOut, "ERR ") {
				return nil, errors.New(bestOut[4:])
			}
			return []byte(bestOut), nil
		}
		return nil, nil
	}
	t.Cleanup(func() { run = old })
}

const list = "zroot\tnone\nzroot/ROOT/default\t/\nzroot/containers\t/containers\nzroot/var\t/var\n"

func TestAt(t *testing.T) {
	(&fake{answers: map[string]string{"list -H -o name,mountpoint": list}}).install(t)
	if ds, ok := At(context.Background(), "/containers/"); !ok || ds != "zroot/containers" {
		t.Fatalf("got %q %v", ds, ok)
	}
	// A folder inside a dataset is not its mountpoint.
	if _, ok := At(context.Background(), "/var/db/fjord/containers"); ok {
		t.Fatal("a plain folder was taken for a dataset")
	}
}

func TestAtNoZFS(t *testing.T) {
	(&fake{answers: map[string]string{"list": "ERR zfs: not found"}}).install(t)
	if _, ok := At(context.Background(), "/containers"); ok {
		t.Fatal("no zfs, yet a dataset")
	}
}

func TestLiveByTagSkipsKeptCopies(t *testing.T) {
	out := strings.Join([]string{
		"zroot/containers/app.kept-2026-11-27-0530\tapp\trollback",
		"zroot/containers/app\tapp\t-",
		"zroot/containers/other\tother\t-",
	}, "\n") + "\n"
	(&fake{answers: map[string]string{"list -H -o name,fjord:stack,fjord:kept-kind": out}}).install(t)

	got, ok := LiveByTag(context.Background(), "app")
	if !ok || got != "zroot/containers/app" {
		t.Fatalf("got %q %v, want zroot/containers/app", got, ok)
	}

	// Only a kept copy exists: must not return it as the live dataset.
	onlyKept := "zroot/containers/app.kept-2026-11-27-0530\tapp\trollback\n"
	(&fake{answers: map[string]string{"list -H -o name,fjord:stack,fjord:kept-kind": onlyKept}}).install(t)
	if got, ok := LiveByTag(context.Background(), "app"); ok {
		t.Fatalf("returned kept copy %q as live dataset", got)
	}
}

func TestCreate(t *testing.T) {
	f := &fake{}
	f.install(t)
	name, err := Create(context.Background(), "zroot/containers", "immich")
	if err != nil || name != "zroot/containers/immich" {
		t.Fatalf("%q %v", name, err)
	}
	if f.ran[0] != "create -o fjord:stack=immich zroot/containers/immich" {
		t.Fatalf("ran %q", f.ran[0])
	}
	if _, err := Create(context.Background(), "zroot/containers", "a/b"); err == nil {
		t.Fatal("a path made it into a dataset name")
	}
}

func TestDestroyOnlyWhatFjordMade(t *testing.T) {
	ctx := context.Background()
	mine := &fake{answers: map[string]string{
		"get -H -r -t filesystem,volume -o name,value,source fjord:stack": "zroot/containers/immich\timmich\tlocal\nzroot/containers/immich/db\timmich\treceived\n",
	}}
	mine.install(t)
	if err := Destroy(ctx, "zroot/containers/immich", "immich"); err != nil {
		t.Fatal(err)
	}
	if mine.ran[len(mine.ran)-1] != "destroy -r zroot/containers/immich" {
		t.Fatalf("ran %v", mine.ran)
	}

	inherited := &fake{answers: map[string]string{
		"get -H -r -t filesystem,volume -o name,value,source fjord:stack": "zroot/containers/immich\timmich\tlocal\nzroot/containers/immich/my-photos\timmich\tinherited from zroot/containers/immich\n",
	}}
	inherited.install(t)
	err := Destroy(ctx, "zroot/containers/immich", "immich")
	if err == nil || !strings.Contains(err.Error(), "zroot/containers/immich/my-photos wasn't made by fjord") {
		t.Fatalf("expected inherited child rejection, got %v", err)
	}
	for _, c := range inherited.ran {
		if strings.HasPrefix(c, "destroy") {
			t.Fatal("destroyed with a user-created child that inherited fjord:stack")
		}
	}

	inheritedSelf := &fake{answers: map[string]string{
		"get -H -r -t filesystem,volume -o name,value,source fjord:stack": "zroot/containers/immich/my-photos\timmich\tinherited from zroot/containers/immich\n",
	}}
	inheritedSelf.install(t)
	if err := Owned(ctx, "zroot/containers/immich/my-photos", "immich"); err == nil || !strings.Contains(err.Error(), "wasn't made by fjord for immich") {
		t.Fatalf("expected inherited self rejection, got %v", err)
	}

	foreign := &fake{answers: map[string]string{
		"get -H -r -t filesystem,volume -o name,value,source fjord:stack": "zroot/containers/immich\timmich\tlocal\nzroot/containers/immich/extra\t-\t-\n",
	}}
	foreign.install(t)
	err = Destroy(ctx, "zroot/containers/immich", "immich")
	if err == nil || !strings.Contains(err.Error(), "zroot/containers/immich/extra wasn't made by fjord") {
		t.Fatalf("got %v", err)
	}
	for _, c := range foreign.ran {
		if strings.HasPrefix(c, "destroy") {
			t.Fatal("destroyed with a child fjord did not make")
		}
	}

	other := &fake{answers: map[string]string{
		"get -H -r -t filesystem,volume -o name,value,source fjord:stack": "zroot/containers/immich\tsomething-else\tlocal\n",
	}}
	other.install(t)
	if err := Destroy(ctx, "zroot/containers/immich", "immich"); err == nil {
		t.Fatal("destroyed a dataset tagged for another stack")
	}
}

func TestLiveByTagIgnoresInheritedChildDatasets(t *testing.T) {
	listOut := strings.Join([]string{
		"zroot/containers/immich/my-photos\timmich\t-",
		"zroot/containers/immich\timmich\t-",
	}, "\n") + "\n"
	getOut := strings.Join([]string{
		"zroot/containers/immich\timmich\tlocal",
		"zroot/containers/immich/my-photos\timmich\tinherited from zroot/containers/immich",
	}, "\n") + "\n"
	(&fake{answers: map[string]string{
		"list -H -o name,fjord:stack,fjord:kept-kind":     listOut,
		"get -H -t filesystem -o name,value,source fjord": getOut,
	}}).install(t)

	got, ok := LiveByTag(context.Background(), "immich")
	if !ok || got != "zroot/containers/immich" {
		t.Fatalf("LiveByTag = %q, %v; want zroot/containers/immich", got, ok)
	}
}

func TestSnapPredicatesAndInternalDirs(t *testing.T) {
	ds := "zroot/containers/app"
	if !IsUpdateSnap(ds, ds+"@fjord-update-1795774303") {
		t.Error("new update snap not recognized")
	}
	if !IsUpdateSnap(ds, ds+"@fjord-1795774303") {
		t.Error("legacy update snap not recognized")
	}
	if IsUpdateSnap(ds, ds+"@fjord-manual-1795774303") {
		t.Error("manual snap misclassified as update snap")
	}
	if !IsManualSnap(ds, ds+"@fjord-manual-1795774303") {
		t.Error("manual snap not recognized")
	}
	if IsFjordSnap(ds, ds+"@user-backup") {
		t.Error("non-fjord snap matched")
	}
	for _, internal := range []string{
		"app.kept-2026-11-27-0530",
		"app.pre-dataset-20261127-0530",
		"app.deleting-1795774600",
	} {
		if !IsInternalDir(internal) {
			t.Errorf("%q not recognized as internal dir", internal)
		}
	}
	if IsInternalDir("app") || IsInternalDir("my-kept-notes") {
		t.Error("normal folder misclassified as internal dir")
	}
}

func TestSnapshotPrunerSkipsManualDeferredAndCloneHeld(t *testing.T) {
	ds := "zroot/containers/app"
	snapList := strings.Join([]string{
		ds + "@user-snap\t1700000000\t1024\toff\t-",
		ds + "@fjord-1700000100\t1700000100\t2048\ton\t" + ds + ".kept-old",
		ds + "@fjord-update-1700000200\t1700000200\t2048\toff\t" + ds + ".kept-active",
		ds + "@fjord-manual-1700000250\t1700000250\t4096\toff\t-",
		ds + "@fjord-update-1700000300\t1700000300\t1000\toff\t-",
		ds + "@fjord-update-1700000400\t1700000400\t1000\toff\t-",
		ds + "@fjord-update-1700000500\t1700000500\t1000\toff\t-",
		ds + "@fjord-update-1700000600\t1700000600\t1000\toff\t-",
		ds + "@fjord-update-1700000700\t1700000700\t1000\toff\t-",
	}, "\n") + "\n"

	f := &fake{answers: map[string]string{
		"list -H -p -t snapshot": snapList,
		// Simulate first prune failing: loop must still prune the second excess snap.
		"destroy -d " + ds + "@fjord-update-1700000300": "ERR dataset is busy",
	}}
	f.install(t)

	got, err := Snapshot(context.Background(), ds, time.Unix(1700000700, 0), 3)
	if err != nil {
		t.Fatal(err)
	}
	if got != ds+"@fjord-update-1700000700" {
		t.Fatalf("got %q", got)
	}

	var destroyed []string
	for _, c := range f.ran {
		if strings.HasPrefix(c, "destroy ") {
			destroyed = append(destroyed, c)
		}
	}
	// 5 countable update snaps (300..700), keep 3 -> must prune 300 and 400 with -d,
	// never touch manual (250), deferred (100), clone-held (200), or user-snap.
	want := []string{
		"destroy -d " + ds + "@fjord-update-1700000300",
		"destroy -d " + ds + "@fjord-update-1700000400",
	}
	if strings.Join(destroyed, "|") != strings.Join(want, "|") {
		t.Fatalf("destroyed %v, want %v", destroyed, want)
	}

	// ListSnapshots with includeDeferred=false must hide the defer_destroy=on snap.
	visible, err := ListSnapshots(context.Background(), ds, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range visible {
		if s.DeferDestroy {
			t.Fatalf("deferred snapshot %s leaked into UI list", s.Name)
		}
	}
}

func TestRollbackRefusesWhenCloneDependsOnNewerSnapshot(t *testing.T) {
	ds := "zroot/containers/app"
	snapList := strings.Join([]string{
		ds + "@fjord-update-1700000100\t1700000100\t1000\toff\t-",
		ds + "@fjord-update-1700000200\t1700000200\t2000\toff\t" + ds + ".kept-2026-11-27-0530",
	}, "\n") + "\n"
	f := &fake{answers: map[string]string{"list -H -p -t snapshot": snapList}}
	f.install(t)

	err := Rollback(context.Background(), ds, ds+"@fjord-update-1700000100")
	if err == nil || !strings.Contains(err.Error(), ".kept-2026-11-27-0530") {
		t.Fatalf("expected clone refusal, got %v", err)
	}
	for _, c := range f.ran {
		if strings.HasPrefix(c, "rollback") {
			t.Fatal("ran zfs rollback despite clone dependency")
		}
	}
}

func TestScheduledSnapshotAndPruneAutomatic(t *testing.T) {
	ds := "zroot/containers/app"
	if !IsScheduledSnap(ds, ds+"@fjord-scheduled-1700000100") || !IsFjordSnap(ds, ds+"@fjord-scheduled-1700000100") {
		t.Fatal("scheduled snapshot not recognized")
	}
	now := time.Unix(1700000000+40*86400, 0)
	snapList := strings.Join([]string{
		ds + "@fjord-manual-1700000000\t1700000000\t1000\toff\t-",
		ds + "@fjord-update-1700000100\t1700000100\t1000\toff\t-",
		ds + "@fjord-scheduled-1700000200\t1700000200\t1000\toff\t-",
		ds + "@fjord-scheduled-1702592000\t1702592000\t1000\toff\t-", // 10 days old
	}, "\n") + "\n"
	f := &fake{answers: map[string]string{"list -H -p -t snapshot": snapList}}
	f.install(t)

	pruned, err := PruneAutomaticSnapshots(context.Background(), ds, 30*24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if pruned != 2 {
		t.Fatalf("pruned=%d, want 2", pruned)
	}
	var destroyed []string
	for _, c := range f.ran {
		if strings.HasPrefix(c, "destroy ") {
			destroyed = append(destroyed, c)
		}
	}
	want := []string{
		"destroy -d " + ds + "@fjord-update-1700000100",
		"destroy -d " + ds + "@fjord-scheduled-1700000200",
	}
	if strings.Join(destroyed, "|") != strings.Join(want, "|") {
		t.Fatalf("destroyed %v, want %v", destroyed, want)
	}

	// Even when every automatic snapshot is older than maxAge, the newest one stays.
	oldOnly := strings.Join([]string{
		ds + "@fjord-update-1700000100\t1700000100\t1000\toff\t-",
		ds + "@fjord-update-1700000200\t1700000200\t1000\toff\t-",
	}, "\n") + "\n"
	f2 := &fake{answers: map[string]string{"list -H -p -t snapshot": oldOnly}}
	f2.install(t)
	pruned2, err := PruneAutomaticSnapshots(context.Background(), ds, 30*24*time.Hour, now)
	if err != nil || pruned2 != 1 {
		t.Fatalf("oldOnly: pruned=%d err=%v, want 1", pruned2, err)
	}
	for _, c := range f2.ran {
		if strings.Contains(c, "@fjord-update-1700000200") && strings.HasPrefix(c, "destroy ") {
			t.Fatalf("pruned newest automatic snapshot: %s", c)
		}
	}
}

func TestDestroySnapshotAllKinds(t *testing.T) {
	ds := "zroot/containers/app"
	f := &fake{answers: map[string]string{
		"get -H -r -t filesystem,volume -o name,value,source fjord:stack": ds + "\tapp\tlocal\n",
		"list -H -p -o used": "4096\n",
	}}
	f.install(t)

	for _, snap := range []string{
		ds + "@fjord-update-1700000100",
		ds + "@fjord-scheduled-1700000100",
		ds + "@fjord-manual-1700000100",
	} {
		if used, err := DestroySnapshot(context.Background(), ds, snap, "app"); err != nil || used != 4096 {
			t.Fatalf("%s: used=%d err=%v", snap, used, err)
		}
	}
	if _, err := DestroySnapshot(context.Background(), ds, ds+"@user-snap", "app"); err == nil {
		t.Fatal("expected error deleting non-fjord snapshot")
	}
}

func TestSnapshotNegativeKeepSkipsCountPrune(t *testing.T) {
	ds := "zroot/containers/app"
	snapList := strings.Join([]string{
		ds + "@fjord-update-1700000100\t1700000100\t1000\toff\t-",
		ds + "@fjord-update-1700000200\t1700000200\t1000\toff\t-",
		ds + "@fjord-update-1700000300\t1700000300\t1000\toff\t-",
		ds + "@fjord-update-1700000400\t1700000400\t1000\toff\t-",
		ds + "@fjord-update-1700000500\t1700000500\t1000\toff\t-",
	}, "\n") + "\n"
	f := &fake{answers: map[string]string{"list -H -p -t snapshot": snapList}}
	f.install(t)

	got, err := Snapshot(context.Background(), ds, time.Unix(1700000500, 0), -1)
	if err != nil || got != ds+"@fjord-update-1700000500" {
		t.Fatalf("got %q err=%v", got, err)
	}
	for _, c := range f.ran {
		if strings.HasPrefix(c, "destroy ") {
			t.Fatalf("negative keep must not count-prune, ran: %s", c)
		}
	}
}

func TestWrittenSinceAndSnapshotExists(t *testing.T) {
	ds := "zroot/containers/app"
	snap := ds + "@fjord-scheduled-1700000000"
	f := &fake{answers: map[string]string{
		"get -Hp -o value written@fjord-scheduled-1700000000 " + ds: "0\n",
		"list -H -t snapshot -o name " + snap:                       snap + "\n",
		"list -H -t snapshot -o name " + ds + "@x":                  "ERR dataset does not exist",
	}}
	f.install(t)

	w, err := WrittenSince(context.Background(), ds, snap)
	if err != nil || w != 0 {
		t.Fatalf("WrittenSince(0) = %d, %v", w, err)
	}
	if !SnapshotExists(context.Background(), snap) {
		t.Fatal("expected SnapshotExists true")
	}
	if SnapshotExists(context.Background(), ds+"@x") {
		t.Fatal("expected SnapshotExists false for missing snap")
	}

	f2 := &fake{answers: map[string]string{
		"get -Hp -o value written@fjord-scheduled-1700000000 " + ds: "40960\n",
	}}
	f2.install(t)
	if w, err := WrittenSince(context.Background(), ds, snap); err != nil || w != 40960 {
		t.Fatalf("WrittenSince(40960) = %d, %v", w, err)
	}

	f3 := &fake{answers: map[string]string{
		"get -Hp -o value written@fjord-scheduled-1700000000 " + ds: "ERR permission denied",
	}}
	f3.install(t)
	if _, err := WrittenSince(context.Background(), ds, snap); err == nil {
		t.Fatal("expected error from failing zfs get written@snap")
	}
}

func TestSnapshotKeepForeverPruneAndDelete(t *testing.T) {
	ds := "zroot/containers/app"
	keptOld := ds + "@fjord-update-1700000100"
	unkeptOld := ds + "@fjord-scheduled-1700000200"
	unkeptNewest := ds + "@fjord-scheduled-1700000300"
	keptNewest := ds + "@fjord-update-1700000400"

	// 1. SetSnapshotKeep toggles fjord:keep=1 and inherit fjord:keep.
	fToggle := &fake{answers: map[string]string{
		"get -H -r -t filesystem,volume -o name,value,source fjord:stack": ds + "\tapp\tlocal\n",
	}}
	fToggle.install(t)
	if err := SetSnapshotKeep(context.Background(), ds, keptOld, "app", true); err != nil {
		t.Fatalf("SetSnapshotKeep true: %v", err)
	}
	if err := SetSnapshotKeep(context.Background(), ds, keptOld, "app", false); err != nil {
		t.Fatalf("SetSnapshotKeep false: %v", err)
	}
	if !strings.Contains(strings.Join(fToggle.ran, "|"), "set fjord:keep=1 "+keptOld) {
		t.Fatalf("missing set fjord:keep=1: %v", fToggle.ran)
	}
	if !strings.Contains(strings.Join(fToggle.ran, "|"), "inherit fjord:keep "+keptOld) {
		t.Fatalf("missing inherit fjord:keep: %v", fToggle.ran)
	}

	// 2. Prune skips kept snapshots AND keeps the newest unkept automatic snapshot
	// even when a kept snapshot is newer than it.
	now := time.Unix(1700000000+60*86400, 0)
	snapList := strings.Join([]string{
		keptOld + "\t1700000100\t1000\toff\t-\t-\t-\t1",
		unkeptOld + "\t1700000200\t1000\toff\t-\t-\t-\t-",
		unkeptNewest + "\t1700000300\t1000\toff\t-\t-\t-\t-",
		keptNewest + "\t1700000400\t1000\toff\t-\t-\t-\t1",
	}, "\n") + "\n"
	fPrune := &fake{answers: map[string]string{"list -H -p -t snapshot": snapList}}
	fPrune.install(t)

	listed, err := ListSnapshots(context.Background(), ds, false)
	if err != nil || len(listed) != 4 || !listed[0].KeepForever || listed[1].KeepForever || !listed[3].KeepForever {
		t.Fatalf("ListSnapshots keepForever flags = %+v, err=%v", listed, err)
	}

	pruned, err := PruneAutomaticSnapshots(context.Background(), ds, 30*24*time.Hour, now)
	if err != nil || pruned != 1 {
		t.Fatalf("pruned=%d err=%v, want 1", pruned, err)
	}
	var destroyed []string
	for _, c := range fPrune.ran {
		if strings.HasPrefix(c, "destroy ") {
			destroyed = append(destroyed, c)
		}
	}
	if strings.Join(destroyed, "|") != "destroy -d "+unkeptOld {
		t.Fatalf("destroyed = %v, want only %s", destroyed, unkeptOld)
	}

	// 3. After "Stop keeping" on keptOld (fjord:keep cleared), keptOld becomes prunable.
	afterStopList := strings.Join([]string{
		keptOld + "\t1700000100\t1000\toff\t-\t-\t-\t-",
		unkeptNewest + "\t1700000300\t1000\toff\t-\t-\t-\t-",
	}, "\n") + "\n"
	fStop := &fake{answers: map[string]string{"list -H -p -t snapshot": afterStopList}}
	fStop.install(t)
	pruned2, err := PruneAutomaticSnapshots(context.Background(), ds, 30*24*time.Hour, now)
	if err != nil || pruned2 != 1 {
		t.Fatalf("after stop keeping: pruned=%d err=%v, want 1", pruned2, err)
	}

	// 4. Delete still works on a kept snapshot.
	fDel := &fake{answers: map[string]string{
		"get -H -r -t filesystem,volume -o name,value,source fjord:stack": ds + "\tapp\tlocal\n",
		"list -H -p -o used": "8192\n",
	}}
	fDel.install(t)
	if used, err := DestroySnapshot(context.Background(), ds, keptNewest, "app"); err != nil || used != 8192 {
		t.Fatalf("DestroySnapshot kept = %d, %v", used, err)
	}
}

func TestCanAdoptAndAdopt(t *testing.T) {
	ctx := context.Background()

	// Happy path: untagged dataset with no children.
	okFake := &fake{answers: map[string]string{
		"list -H -r -o name,fjord:stack,fjord:kept-kind -t filesystem,volume zroot/apps/radarr": "zroot/apps/radarr\t-\t-\n",
	}}
	okFake.install(t)
	if err := Adopt(ctx, "zroot/apps/radarr", "radarr"); err != nil {
		t.Fatalf("Adopt failed: %v", err)
	}
	if len(okFake.ran) < 2 || okFake.ran[1] != "set fjord:stack=radarr zroot/apps/radarr" {
		t.Fatalf("ran = %v", okFake.ran)
	}

	// Reject boot environment and pool root without calling zfs.
	if err := CanAdopt(ctx, "zroot/ROOT/default", "radarr"); err == nil {
		t.Fatal("expected boot env rejection")
	}
	if err := CanAdopt(ctx, "zroot", "radarr"); err == nil {
		t.Fatal("expected pool root rejection")
	}

	// Reject dataset already managed by another stack.
	otherFake := &fake{answers: map[string]string{
		"list -H -r -o name,fjord:stack,fjord:kept-kind -t filesystem,volume zroot/apps/radarr": "zroot/apps/radarr\tsonarr\t-\n",
	}}
	otherFake.install(t)
	if err := CanAdopt(ctx, "zroot/apps/radarr", "radarr"); err == nil || !strings.Contains(err.Error(), "already managed by sonarr") {
		t.Fatalf("expected other stack rejection, got %v", err)
	}

	// Reject kept copy.
	keptFake := &fake{answers: map[string]string{
		"list -H -r -o name,fjord:stack,fjord:kept-kind -t filesystem,volume zroot/apps/radarr": "zroot/apps/radarr\t-\trollback\n",
	}}
	keptFake.install(t)
	if err := CanAdopt(ctx, "zroot/apps/radarr", "radarr"); err == nil || !strings.Contains(err.Error(), "kept backup copy") {
		t.Fatalf("expected kept copy rejection, got %v", err)
	}

	// Reject dataset with child dataset.
	childFake := &fake{answers: map[string]string{
		"list -H -r -o name,fjord:stack,fjord:kept-kind -t filesystem,volume zroot/apps/radarr": "zroot/apps/radarr\t-\t-\nzroot/apps/radarr/db\t-\t-\n",
	}}
	childFake.install(t)
	if err := CanAdopt(ctx, "zroot/apps/radarr", "radarr"); err == nil || !strings.Contains(err.Error(), "child dataset zroot/apps/radarr/db") {
		t.Fatalf("expected child dataset rejection, got %v", err)
	}
}
