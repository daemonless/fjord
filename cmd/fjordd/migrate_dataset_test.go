package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestCopyTreePreserving(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "data.db"), []byte("hello-fjord"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data.db", filepath.Join(src, "sub", "link.db")); err != nil {
		t.Fatal(err)
	}

	if err := copyTreePreserving(context.Background(), src, dst); err != nil {
		t.Fatalf("copyTreePreserving: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dst, "sub", "data.db"))
	if err != nil || string(got) != "hello-fjord" {
		t.Fatalf("copied data=%q err=%v", string(got), err)
	}
	fi, err := os.Stat(filepath.Join(dst, "sub", "data.db"))
	if err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode=%v err=%v, want 0640", fi.Mode().Perm(), err)
	}
	target, err := os.Readlink(filepath.Join(dst, "sub", "link.db"))
	if err != nil || target != "data.db" {
		t.Fatalf("symlink=%q err=%v", target, err)
	}
}

func TestReconcileMigrateDatasetRestoresBackupFolder(t *testing.T) {
	root := t.TempDir()
	orig := filepath.Join(root, "syncthing")
	backup := orig + ".pre-dataset-20261127-100000"
	if err := os.MkdirAll(backup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "marker"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	note := reconcileMigrateDataset(context.Background(), "syncthing", "", backup)
	if !strings.Contains(strings.ToLower(note), "restart interrupted") {
		t.Fatalf("expected restart-interrupted recovery note, got %q", note)
	}
	if _, err := os.Stat(filepath.Join(orig, "marker")); err != nil {
		t.Fatalf("original folder not restored: %v", err)
	}
}

func TestReconcilePendingCrossLocationRevertsStackPaths(t *testing.T) {
	fjordRoot := t.TempDir()
	mgr := stack.NewManager(fjordRoot)
	srcDir := filepath.Join(t.TempDir(), "old-loc", "demo")
	dstDir := filepath.Join(t.TempDir(), "new-loc", "demo")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "payload.bin"), []byte("intact-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate crash right after compose.yaml, .env, and appjail-director.yml were
	// rewritten to dstDir, while PendingDatasetOp is still set and srcDir is intact.
	st := &stack.Stack{
		Name:    "demo",
		Compose: "services:\n  app:\n    image: nginx\n    volumes:\n      - " + dstDir + ":/config\n",
		Env:     "DATA_DIR=" + dstDir + "\n",
	}
	if err := mgr.Save(st); err != nil {
		t.Fatal(err)
	}
	saved, err := mgr.Get("demo")
	if err != nil {
		t.Fatal(err)
	}
	dirPath := filepath.Join(saved.Dir, "appjail-director.yml")
	if err := os.WriteFile(dirPath, []byte("volumes:\n  - "+dstDir+":/config\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("demo", &stack.State{
		Engine: "podman",
		PendingDatasetOp: &stack.PendingDatasetOp{
			Kind:        "migrate_dataset",
			LiveDataset: "",
			SourceDir:   srcDir,
			TargetDir:   dstDir,
			StartedAt:   time.Now(),
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv := &server{manager: mgr, fjordRoot: fjordRoot}
	reconcilePendingDatasetOp(srv, "demo")

	after, err := mgr.Get("demo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(after.Compose, srcDir+":/config") || strings.Contains(after.Compose, dstDir) {
		t.Fatalf("compose.yaml not reverted to source dir:\n%s", after.Compose)
	}
	if !strings.Contains(after.Env, "DATA_DIR="+srcDir) || strings.Contains(after.Env, dstDir) {
		t.Fatalf(".env not reverted to source dir:\n%s", after.Env)
	}
	dirAfter, err := os.ReadFile(dirPath)
	if err != nil || !strings.Contains(string(dirAfter), srcDir+":/config") || strings.Contains(string(dirAfter), dstDir) {
		t.Fatalf("appjail-director.yml not reverted:\n%s (err=%v)", string(dirAfter), err)
	}
	if after.State != nil && after.State.PendingDatasetOp != nil {
		t.Fatalf("expected PendingDatasetOp cleared, got %+v", after.State.PendingDatasetOp)
	}
}

func TestIsBootEnv(t *testing.T) {
	if !dataset.IsBootEnv("zroot/ROOT/default") || !dataset.IsBootEnv("zroot/ROOT") {
		t.Fatal("boot env not detected")
	}
	if dataset.IsBootEnv("zroot/containers") || dataset.IsBootEnv("tank/apps") {
		t.Fatal("normal dataset flagged as boot env")
	}
}

func TestRewritePathPrefix(t *testing.T) {
	in := "CONFIG_DATA=/containers/zensical/config\nROOT=/containers/zensical\nOTHER=/containers/zensical2/config\nPREFIX=/mnt/containers/zensical/config\n"
	got, changed := rewritePathPrefix(in, "/containers/zensical", "/apps/zensical")
	if !changed {
		t.Fatal("expected rewritePathPrefix to report changed")
	}
	want := "CONFIG_DATA=/apps/zensical/config\nROOT=/apps/zensical\nOTHER=/containers/zensical2/config\nPREFIX=/mnt/containers/zensical/config\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	compose := "services:\n  app:\n    volumes:\n      - \"/containers/zensical/config:/config\"\n      - /containers/zensical:/data:ro\n"
	gotC, changedC := rewritePathPrefix(compose, "/containers/zensical", "/apps/zensical")
	if !changedC {
		t.Fatal("expected compose rewrite")
	}
	wantC := "services:\n  app:\n    volumes:\n      - \"/apps/zensical/config:/config\"\n      - /apps/zensical:/data:ro\n"
	if gotC != wantC {
		t.Fatalf("compose got:\n%s\nwant:\n%s", gotC, wantC)
	}
}

func TestMigrateAllTrackerLifecycleAndCancel(t *testing.T) {
	var tr migrateAllTracker
	if tr.snapshot() != nil {
		t.Fatal("expected nil snapshot before any run")
	}
	if !tr.begin(3, false) {
		t.Fatal("expected first begin to succeed")
	}
	if tr.begin(2, true) {
		t.Fatal("expected second begin while running to be rejected")
	}
	if !tr.setCurrent("radarr") {
		t.Fatal("expected setCurrent before cancel to succeed")
	}
	tr.record("radarr", nil)
	if !tr.setCurrent("sonarr") {
		t.Fatal("expected setCurrent for second app to succeed")
	}
	tr.record("sonarr", errors.New("busy"))
	if !tr.cancel() {
		t.Fatal("expected cancel while running to return true")
	}
	if tr.setCurrent("prowlarr") {
		t.Fatal("expected setCurrent after cancel to return false")
	}
	tr.finish()
	snap := tr.snapshot()
	if snap == nil {
		t.Fatal("expected finished snapshot to remain visible")
	}
	if snap.Running || snap.Stopping || snap.Current != "" {
		t.Fatalf("unexpected finished state: %+v", snap)
	}
	if snap.Total != 3 || snap.Done != 2 || len(snap.Moved) != 1 || snap.Moved[0] != "radarr" {
		t.Fatalf("unexpected counts/moved: %+v", snap)
	}
	if snap.Failed["sonarr"] != "busy" {
		t.Fatalf("unexpected failed map: %+v", snap.Failed)
	}
	if tr.cancel() {
		t.Fatal("expected cancel when idle to return false")
	}
}

func TestRevertMigratedStackPathsErrorAndSuccess(t *testing.T) {
	fjordRoot := t.TempDir()
	mgr := stack.NewManager(fjordRoot)
	srcDir := filepath.Join(t.TempDir(), "old-loc", "demo")
	dstDir := filepath.Join(t.TempDir(), "new-loc", "demo")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if reverted, err := revertMigratedStackPaths(mgr, "missing", srcDir, dstDir); err == nil || reverted {
		t.Fatalf("missing stack: got reverted=%v err=%v, want false + error", reverted, err)
	}

	st := &stack.Stack{
		Name:    "demo",
		Compose: "services:\n  app:\n    image: nginx\n    volumes:\n      - " + dstDir + ":/config\n",
		Env:     "DATA_DIR=" + dstDir + "\n",
	}
	if err := mgr.Save(st); err != nil {
		t.Fatal(err)
	}
	saved, err := mgr.Get("demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("demo", &stack.State{
		Engine: "podman",
		PendingDatasetOp: &stack.PendingDatasetOp{
			Kind:        "migrate_dataset",
			LiveDataset: "zroot/apps/demo",
			SourceDir:   srcDir,
			TargetDir:   dstDir,
			StartedAt:   time.Now(),
		},
	}); err != nil {
		t.Fatal(err)
	}

	if os.Geteuid() != 0 {
		// Fail stack config rewrite via read-only stack dir; reconcilePendingDatasetOp
		// must abort before destroying LiveDataset or clearing PendingDatasetOp.
		zfsLog := filepath.Join(t.TempDir(), "zfs.log")
		binDir := t.TempDir()
		zfsScript := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"" + zfsLog + "\"\nexit 0\n"
		if err := os.WriteFile(filepath.Join(binDir, "zfs"), []byte(zfsScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

		if err := os.Chmod(saved.Dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(saved.Dir, 0o755) })

		reverted, rerr := revertMigratedStackPaths(mgr, "demo", srcDir, dstDir)
		if rerr == nil || reverted {
			t.Fatalf("read-only stack dir: got reverted=%v err=%v, want false + error", reverted, rerr)
		}
		srv := &server{manager: mgr, fjordRoot: fjordRoot}
		reconcilePendingDatasetOp(srv, "demo")
		if _, err := os.Stat(zfsLog); !os.IsNotExist(err) {
			t.Errorf("zfs should not be invoked when config revert fails, stat err=%v", err)
		}
		afterFail, err := mgr.Get("demo")
		if err != nil {
			t.Fatal(err)
		}
		if afterFail.State == nil || afterFail.State.PendingDatasetOp == nil {
			t.Fatalf("PendingDatasetOp must remain set when config revert fails, got %+v", afterFail.State)
		}

		if err := os.Chmod(saved.Dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	reverted, err := revertMigratedStackPaths(mgr, "demo", srcDir, dstDir)
	if err != nil || !reverted {
		t.Fatalf("writable revert: got reverted=%v err=%v, want true + nil", reverted, err)
	}
	after, err := mgr.Get("demo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(after.Compose, srcDir+":/config") || strings.Contains(after.Compose, dstDir) {
		t.Fatalf("compose.yaml not reverted:\n%s", after.Compose)
	}
	if !strings.Contains(after.Env, "DATA_DIR="+srcDir) || strings.Contains(after.Env, dstDir) {
		t.Fatalf(".env not reverted:\n%s", after.Env)
	}
}

func TestStackHasRewritablePathRejectsPartialCrossLocationMounts(t *testing.T) {
	srcDir := "/oldloc/myapp"

	// All app-data mounts rewrite cleanly (both literal and full .env variable),
	// while an unrelated external media mount outside srcDir stays allowed.
	clean := &stack.Stack{
		Name: "myapp",
		Compose: strings.Join([]string{
			"services:",
			"  web:",
			"    image: nginx",
			"    volumes:",
			"      - /oldloc/myapp/config:/config",
			"      - ${DB_DATA}:/var/lib/postgresql/data",
			"      - /tank/media:/media:ro",
		}, "\n") + "\n",
		Env: "DB_DATA=/oldloc/myapp/db\n",
	}
	if !stackHasRewritablePath(clean, srcDir) {
		t.Fatal("expected clean literal + full-var stack to be rewritable")
	}

	// Mixed literal /oldloc/myapp/config and split ${BASE}/myapp/db (BASE=/oldloc)
	// leaves db mounted inside /oldloc/myapp after rewriting and must be rejected.
	mixed := &stack.Stack{
		Name: "myapp",
		Compose: strings.Join([]string{
			"services:",
			"  web:",
			"    image: nginx",
			"    volumes:",
			"      - /oldloc/myapp/config:/config",
			"  db:",
			"    image: postgres:17",
			"    volumes:",
			"      - ${BASE}/myapp/db:/var/lib/postgresql/data",
		}, "\n") + "\n",
		Env: "BASE=/oldloc\n",
	}
	if stackHasRewritablePath(mixed, srcDir) {
		t.Fatal("expected mixed literal + split ${BASE}/myapp mount to be rejected")
	}

	// End-to-end cross-location plan and migrateStackToDataset refusal:
	// SourceDir must stay intact on disk when keepOld=false.
	tmp := t.TempDir()
	oldLoc := filepath.Join(tmp, "oldloc")
	newLoc := filepath.Join(tmp, "apps")
	realSrc := filepath.Join(oldLoc, "myapp")
	if err := os.MkdirAll(filepath.Join(realSrc, "db"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(realSrc, "db", "PG_VERSION")
	if err := os.WriteFile(marker, []byte("17\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newLoc, 0o755); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	zfsScript := strings.Join([]string{
		"#!/bin/sh",
		"case \"$*\" in",
		"  'list -H -o name -t pool') printf 'zroot\\n' ;;",
		"  'list -H -o name,mountpoint -t filesystem') printf 'zroot/ROOT/default\\t/\\nzroot/apps\\t" + newLoc + "\\n' ;;",
		"  'list -H -o name,fjord:stack,fjord:kept-kind -t filesystem') exit 0 ;;",
		"  'list -H -p -o available zroot/apps') printf '10737418240\\n' ;;",
		"  *) exit 1 ;;",
		"esac",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(binDir, "zfs"), []byte(zfsScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	fjordRoot := t.TempDir()
	if err := saveSettings(fjordRoot, savedSettings{
		AppData: []string{newLoc, oldLoc},
	}); err != nil {
		t.Fatal(err)
	}
	mgr := stack.NewManager(filepath.Join(fjordRoot, "stacks"))
	mixedOnDisk := &stack.Stack{
		Name: "myapp",
		Compose: strings.Join([]string{
			"services:",
			"  web:",
			"    image: nginx",
			"    volumes:",
			"      - " + realSrc + "/config:/config",
			"  db:",
			"    image: postgres:17",
			"    volumes:",
			"      - ${BASE}/myapp/db:/var/lib/postgresql/data",
		}, "\n") + "\n",
		Env: "BASE=" + oldLoc + "\n",
	}
	if err := mgr.Save(mixedOnDisk); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("myapp", &stack.State{Engine: "podman", DesiredState: "stopped"}); err != nil {
		t.Fatal(err)
	}
	saved, err := mgr.Get("myapp")
	if err != nil {
		t.Fatal(err)
	}

	srv := &server{manager: mgr, fjordRoot: fjordRoot}
	plan := srv.planMigrateDataset(context.Background(), saved)
	if plan.Eligible {
		t.Fatalf("expected planMigrateDataset to refuse partial rewrite, got %+v", plan)
	}
	_, status, merr := srv.migrateStackToDataset(context.Background(), "myapp", false, "you", nil)
	if merr == nil || status != 409 {
		t.Fatalf("expected 409 conflict on partial rewrite, got status=%d err=%v", status, merr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("SourceDir marker was removed despite refused migration: %v", err)
	}
}

func TestPlanAndAdoptExistingDataset(t *testing.T) {
	tmp := t.TempDir()
	appsLoc := filepath.Join(tmp, "apps")
	appDir := filepath.Join(appsLoc, "radarr")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(appDir, "config.xml")
	if err := os.WriteFile(marker, []byte("<Config/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	logFile := filepath.Join(tmp, "zfs.log")
	binDir := t.TempDir()
	zfsScript := strings.Join([]string{
		"#!/bin/sh",
		"printf '%s\\n' \"$*\" >> " + logFile,
		"case \"$*\" in",
		"  'list -H -d 0 -o name -t filesystem') printf 'zroot\\n' ;;",
		"  'list -H -o name,mountpoint,canmount,mounted -t filesystem') printf 'zroot/ROOT/default\\t/\\ton\\tyes\\nzroot/apps\\t" + appsLoc + "\\ton\\tyes\\nzroot/apps/radarr\\t" + appDir + "\\ton\\tyes\\n' ;;",
		"  'list -H -o name,fjord:stack,fjord:kept-kind -t filesystem') printf 'zroot/apps/radarr\\t-\\t-\\n' ;;",
		"  'list -H -r -o name,fjord:stack,fjord:kept-kind -t filesystem,volume zroot/apps/radarr') printf 'zroot/apps/radarr\\t-\\t-\\n' ;;",
		"  'set fjord:stack=radarr zroot/apps/radarr') exit 0 ;;",
		"  'snapshot '*) exit 0 ;;",
		"  'get -H -o name,value,source fjord:stack') printf 'zroot/apps/radarr\\t-\\t-\\n' ;;",
		"  *) exit 1 ;;",
		"esac",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(binDir, "zfs"), []byte(zfsScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	fjordRoot := t.TempDir()
	if err := saveSettings(fjordRoot, savedSettings{AppData: []string{appsLoc}}); err != nil {
		t.Fatal(err)
	}
	mgr := stack.NewManager(filepath.Join(fjordRoot, "stacks"))
	if err := mgr.Save(&stack.Stack{
		Name:    "radarr",
		Compose: "services:\n  radarr:\n    image: ghcr.io/example/radarr:latest\n    volumes:\n      - " + appDir + ":/config\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("radarr", &stack.State{Engine: "podman", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}
	saved, err := mgr.Get("radarr")
	if err != nil {
		t.Fatal(err)
	}

	srv := &server{manager: mgr, fjordRoot: fjordRoot}
	plan := srv.planMigrateDataset(context.Background(), saved)
	if !plan.Eligible || !plan.ExistingDataset {
		t.Fatalf("expected Eligible+ExistingDataset, got %+v", plan)
	}
	if plan.TargetDataset != "zroot/apps/radarr" || plan.TargetDir != appDir || plan.CrossLocation {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	res, status, err := srv.migrateStackToDataset(context.Background(), "radarr", true, "you", nil)
	if err != nil || status != 200 {
		t.Fatalf("migrateStackToDataset failed: status=%d err=%v", status, err)
	}
	if !res.Adopted || res.Dataset != "zroot/apps/radarr" || res.BackupDir != "" {
		t.Fatalf("unexpected result: %+v", res)
	}

	after, err := mgr.Get("radarr")
	if err != nil {
		t.Fatal(err)
	}
	if after.State == nil || after.State.Dataset != "zroot/apps/radarr" {
		t.Fatalf("state.Dataset not updated: %+v", after.State)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("data file missing after adopt: %v", err)
	}
	zfsLog, _ := os.ReadFile(logFile)
	if !strings.Contains(string(zfsLog), "set fjord:stack=radarr zroot/apps/radarr") {
		t.Fatalf("expected zfs set tag call, got:\n%s", string(zfsLog))
	}
	if strings.Contains(string(zfsLog), "create ") {
		t.Fatalf("must not run zfs create when adopting existing dataset:\n%s", string(zfsLog))
	}
}

func TestPlanMigrateRefusesSameLocationExistingUnmountedDataset(t *testing.T) {
	tmp := t.TempDir()
	appsLoc := filepath.Join(tmp, "apps")
	appDir := filepath.Join(appsLoc, "sonarr")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	zfsScript := strings.Join([]string{
		"#!/bin/sh",
		"case \"$*\" in",
		"  'list -H -d 0 -o name -t filesystem') printf 'zroot\\n' ;;",
		"  'list -H -o name,mountpoint,canmount,mounted -t filesystem') printf 'zroot/ROOT/default\\t/\\ton\\tyes\\nzroot/apps\\t" + appsLoc + "\\ton\\tyes\\n' ;;",
		"  'list -H -o name,fjord:stack,fjord:kept-kind -t filesystem') exit 0 ;;",
		"  'list -H -o name -t filesystem zroot/apps/sonarr') printf 'zroot/apps/sonarr\\n' ;;",
		"  *) exit 1 ;;",
		"esac",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(binDir, "zfs"), []byte(zfsScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	fjordRoot := t.TempDir()
	if err := saveSettings(fjordRoot, savedSettings{AppData: []string{appsLoc}}); err != nil {
		t.Fatal(err)
	}
	mgr := stack.NewManager(filepath.Join(fjordRoot, "stacks"))
	if err := mgr.Save(&stack.Stack{
		Name:    "sonarr",
		Compose: "services:\n  sonarr:\n    image: ghcr.io/example/sonarr:latest\n    volumes:\n      - " + appDir + ":/config\n",
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := mgr.Get("sonarr")
	if err != nil {
		t.Fatal(err)
	}

	srv := &server{manager: mgr, fjordRoot: fjordRoot}
	plan := srv.planMigrateDataset(context.Background(), saved)
	if plan.Eligible || !strings.Contains(plan.Reason, "zroot/apps/sonarr already exists but is not mounted at") {
		t.Fatalf("expected already exists refusal, got %+v", plan)
	}
}
