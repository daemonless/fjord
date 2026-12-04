package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
)

// Dataset hooks replaced by tests.
var (
	snapshotBeforeUpdateFn    = dataset.Snapshot
	pruneAutomaticSnapshotsFn = dataset.PruneAutomaticSnapshots
	setSnapshotKeepFn         = dataset.SetSnapshotKeep
	liveDatasetByTagFn        = dataset.LiveByTag
)

// resolveStackDataset returns the stack's live ZFS dataset from state.json,
// falling back to the ZFS fjord:stack tag for adopted datasets whose state
// does not yet record the dataset name.
func resolveStackDataset(ctx context.Context, name string, state *stack.State) string {
	if state != nil && state.Dataset != "" {
		return state.Dataset
	}
	if ds, ok := liveDatasetByTagFn(ctx, name); ok {
		return ds
	}
	return ""
}

// shouldSkipSnapshotPrune reports whether automatic snapshot pruning should be
// paused for name so a failing stack never ages out its last good snapshot.
func (s *server) shouldSkipSnapshotPrune(name string, state *stack.State) bool {
	if state == nil || state.LastFailure != nil || state.AutoRollback != nil || state.HasFailureNotice(stack.NoticeAutoUpdate) {
		return true
	}
	return s != nil && s.health.hasActiveFailure(name)
}

// pinUpdateSnapshotOnFailure marks state.UpdateSnapshot with fjord:keep=1 so a
// failed update's pre-update snapshot stays protected from retention pruning.
func (s *server) pinUpdateSnapshotOnFailure(ctx context.Context, name string, state *stack.State) {
	if state == nil || state.UpdateSnapshot == "" {
		return
	}
	ds := resolveStackDataset(ctx, name, state)
	if ds == "" {
		ds, _, _ = strings.Cut(state.UpdateSnapshot, "@")
	}
	if ds == "" {
		return
	}
	if err := setSnapshotKeepFn(ctx, ds, state.UpdateSnapshot, name, true); err != nil {
		log.Printf("pin failed update snapshot %s: %v", state.UpdateSnapshot, err)
	}
}

// updateSnapshotIsRecent reports whether snap is a <ds>@fjord-update-<unix>
// snapshot taken within maxAge of now.
func updateSnapshotIsRecent(snap string, now time.Time, maxAge time.Duration) bool {
	_, rest, ok := strings.Cut(snap, "@")
	if !ok {
		return false
	}
	tail, ok := strings.CutPrefix(rest, dataset.UpdateSnapPrefix)
	if !ok || tail == "" {
		return false
	}
	sec, err := strconv.ParseInt(tail, 10, 64)
	if err != nil || sec <= 0 {
		return false
	}
	return now.Sub(time.Unix(sec, 0)) <= maxAge
}

// snapshotBeforeUpdate takes an automatic pre-update ZFS restore point of a
// stack's own dataset and records it in state.json. Plain-folder stacks and
// stacks whose restore point policy is "off" are skipped (and any stale
// UpdateSnapshot from an earlier update is cleared). Returns an error
// when snapshotting an eligible stack fails so automatic updates abort safely.
func (s *server) snapshotBeforeUpdate(ctx context.Context, st *stack.Stack) (string, error) {
	if st == nil || st.State == nil {
		return "", nil
	}
	clearStale := func() {
		if st.State.UpdateSnapshot == "" {
			return
		}
		st.State.UpdateSnapshot = ""
		_ = s.manager.UpdateState(st.Name, func(state *stack.State) *stack.State {
			if state == nil {
				return nil
			}
			state.UpdateSnapshot = ""
			return state
		})
	}
	if effectiveRestorePointPolicy(st.State) == rpPolicyOff {
		clearStale()
		return "", nil
	}
	snapCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ds := resolveStackDataset(snapCtx, st.Name, st.State)
	if ds == "" {
		clearStale()
		return "", nil
	}
	_, retDays, _ := restorePointSettingsOf(loadSettings(s.fjordRoot))
	now := time.Now()
	_, imagesJSON := currentStackVersionImage(snapCtx, s, st)
	snap, err := snapshotBeforeUpdateFn(snapCtx, ds, now, -1, imagesJSON)
	if err != nil {
		log.Printf("update %s: snapshot %s: %v", st.Name, ds, err)
		return "[fjord] no snapshot of its data before this update: " + err.Error() + "\n", err
	}
	if !s.shouldSkipSnapshotPrune(st.Name, st.State) {
		_, _ = pruneAutomaticSnapshotsFn(snapCtx, ds, time.Duration(retDays)*24*time.Hour, now.UTC())
	}
	if err := s.manager.UpdateState(st.Name, func(state *stack.State) *stack.State {
		if state == nil {
			return nil
		}
		state.UpdateSnapshot = snap
		return state
	}); err != nil {
		log.Printf("update %s: record snapshot: %v", st.Name, err)
	}
	return "[fjord] data snapshot saved: " + snap + "\n", nil
}

// reconcilePendingDatasetOp recovers a stack whose ZFS rename/clone/promote
// was interrupted by a daemon crash or power loss. Runs before start-on-boot
// so no container ever starts on an empty directory.
func reconcilePendingDatasetOp(srv *server, name string) {
	st, err := srv.manager.Get(name)
	if err != nil || st.State == nil || st.State.PendingDatasetOp == nil {
		return
	}
	op := st.State.PendingDatasetOp
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var note string
	if op.Kind == "migrate_dataset" {
		if op.KeptDataset == "" && op.SourceDir != "" && op.TargetDir != "" {
			if _, serr := os.Stat(op.SourceDir); serr == nil {
				reverted, rerr := revertMigratedStackPaths(srv.manager, name, op.SourceDir, op.TargetDir)
				if rerr != nil {
					log.Printf("start-on-boot: %s: could not restore stack paths to %s (%v); leaving dataset %s untouched", name, op.SourceDir, rerr, op.LiveDataset)
					return
				}
				note = reconcileMigrateDataset(ctx, name, op.LiveDataset, op.KeptDataset)
				if reverted && note == "" {
					note = "A restart interrupted moving data to a dataset; restored the stack paths to the original folder"
				}
			}
		} else {
			note = reconcileMigrateDataset(ctx, name, op.LiveDataset, op.KeptDataset)
		}
	} else {
		note = dataset.ReconcilePending(ctx, op.LiveDataset, op.KeptDataset, op.NewKeptDataset, op.DropDataset, op.LocalMP)
	}
	if note != "" {
		log.Printf("start-on-boot: %s: %s", name, note)
		n := newNote(history.Rollback, history.ByBoot)
		n.detail = note
		srv.writeHistory(name, n, false, "")
	}
	_ = srv.manager.UpdateState(name, func(state *stack.State) *stack.State {
		if state == nil {
			return nil
		}
		state.PendingDatasetOp = nil
		return state
	})
}

// appDataset gives a new install its own ZFS dataset, <parent>/<slug>, when
// its data location is a dataset's mountpoint and the app keeps data in
// <base>/<slug>: one snapshot then covers the whole app. A plain folder, a
// host without ZFS, or a folder that is already there keeps folders as
// before. Best effort: a dataset that cannot be made leaves the install on
// folders. Returns the dataset's name, or "".
func (s *server) appDataset(ctx context.Context, base, slug string, dirs []manifest.ProvisionDir) string {
	own := filepath.Join(base, slug)
	var first *manifest.ProvisionDir
	for i, d := range dirs {
		if d.Path == own || strings.HasPrefix(d.Path, own+string(filepath.Separator)) {
			first = &dirs[i]
			break
		}
	}
	if first == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := os.Lstat(own); err == nil {
		// Already there (data being adopted): left as it is. A dataset fjord
		// made for an earlier install under this name is the app's own
		// again, restore points and all.
		return keptDatasetAt(ctx, own, slug)
	}
	parent, ok := dataset.At(ctx, base)
	if !ok {
		return ""
	}
	name, err := dataset.Create(ctx, parent, slug)
	if err != nil {
		log.Printf("install %s: no dataset of its own, folders instead: %v", slug, err)
		return ""
	}
	// Owned as the folder would have been: made by Provision, the app's own
	// level went to its user.
	if err := os.Chown(own, first.Uid, first.Gid); err != nil {
		log.Printf("install %s: chown %s: %v", slug, own, err)
	}
	if err := os.Chmod(own, first.Mode); err != nil {
		log.Printf("install %s: chmod %s: %v", slug, own, err)
	}
	log.Printf("install %s: data in its own dataset %s", slug, name)
	return name
}
