package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

type failUpdateBackend struct {
	engine.Backend
	updateStream string
	updateErr    error
}

func (b *failUpdateBackend) Name() string { return "podman" }
func (b *failUpdateBackend) Update(_ context.Context, _ *stack.Stack, _ []string) (io.ReadCloser, error) {
	if b.updateErr != nil {
		return nil, b.updateErr
	}
	return io.NopCloser(strings.NewReader(b.updateStream)), nil
}
func (b *failUpdateBackend) RunningImages(_ context.Context, _ *stack.Stack) ([]engine.RunningImage, error) {
	return []engine.RunningImage{{Service: "web", Ref: "ghcr.io/example/app:1.0", Digest: "sha256:old"}}, nil
}

func stubZFSSafetyHooks(t *testing.T) {
	t.Helper()
	stubRPHooks(t)
	oldBefore := snapshotBeforeUpdateFn
	oldKeep := setSnapshotKeepFn
	oldLive := liveDatasetByTagFn
	t.Cleanup(func() {
		snapshotBeforeUpdateFn = oldBefore
		setSnapshotKeepFn = oldKeep
		liveDatasetByTagFn = oldLive
	})
}

func TestFailedUpdatePinsSnapshotAndSkipsPruning(t *testing.T) {
	stubZFSSafetyHooks(t)
	root := t.TempDir()
	be := &failUpdateBackend{
		Backend:      engine.Unavailable("podman"),
		updateStream: "pulling...\n[error] manifest unknown\n",
	}
	s := &server{
		manager:   stack.NewManager(root + "/stacks"),
		fjordRoot: root,
		hist:      history.New(root),
		rpSched:   newRPScheduleState(root),
		backends:  map[string]engine.Backend{"podman": be},
		defEngine: "podman",
		health:    newHealthMonitor(),
	}

	if err := s.manager.Save(&stack.Stack{
		Name:    "app",
		Compose: "services:\n  web:\n    image: ghcr.io/example/app:bad\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.UpdateState("app", func(*stack.State) *stack.State {
		return &stack.State{
			SchemaVersion:      1,
			DesiredState:       "running",
			Engine:             "podman",
			Dataset:            "zroot/containers/app",
			RestorePointPolicy: "daily",
		}
	}); err != nil {
		t.Fatal(err)
	}

	const preSnap = "zroot/containers/app@fjord-update-1795774600"
	snapshotBeforeUpdateFn = func(_ context.Context, ds string, _ time.Time, _ int, _ ...string) (string, error) {
		return preSnap, nil
	}
	var pinned []string
	setSnapshotKeepFn = func(_ context.Context, ds, snap, stackName string, keep bool) error {
		pinned = append(pinned, fmt.Sprintf("%s|%s|%s|%v", ds, snap, stackName, keep))
		return nil
	}
	var pruned []string
	pruneAutomaticSnapshotsFn = func(_ context.Context, ds string, _ time.Duration, _ time.Time) (int, error) {
		pruned = append(pruned, ds)
		return 0, nil
	}
	snapshotScheduledFn = func(_ context.Context, ds string, at time.Time, _ ...string) (string, error) {
		return fmt.Sprintf("%s@%s%d", ds, dataset.ScheduledSnapPrefix, at.Unix()), nil
	}

	_ = s.runDetachedUpdate("app", nil, history.ByYou)

	wantPinned := []string{"zroot/containers/app|" + preSnap + "|app|true"}
	if !slices.Equal(pinned, wantPinned) {
		t.Fatalf("pinned = %v, want %v", pinned, wantPinned)
	}
	state, err := s.manager.LoadState("app")
	if err != nil || state == nil || state.LastFailure == nil {
		t.Fatalf("expected LastFailure after failed update, got %+v (err=%v)", state, err)
	}
	if state.UpdateSnapshot != preSnap {
		t.Fatalf("UpdateSnapshot = %q, want %q", state.UpdateSnapshot, preSnap)
	}

	// Daily restore points pass must still run snapshotScheduledFn, but MUST skip pruning while LastFailure is set.
	pruned = nil
	rec := s.runDailyRestorePointsPass(history.ByAutomatic, time.Date(2026, 12, 5, 2, 0, 0, 0, time.Local))
	if rec.Saved != 1 || len(pruned) != 0 {
		t.Fatalf("LastFailure active: rec=%+v pruned=%v, want saved=1 and pruned=empty", rec, pruned)
	}

	// AutoRollback or active health failure also skips pruning.
	if err := s.manager.UpdateState("app", func(st *stack.State) *stack.State {
		st.LastFailure = nil
		st.AutoRollback = &stack.AutoRollback{At: time.Now(), Why: "crashed"}
		return st
	}); err != nil {
		t.Fatal(err)
	}
	if !s.shouldSkipSnapshotPrune("app", &stack.State{AutoRollback: &stack.AutoRollback{}}) {
		t.Fatal("expected AutoRollback to skip snapshot pruning")
	}
	s.rpSched.auto = rpRunRecord{}
	rec2 := s.runDailyRestorePointsPass(history.ByAutomatic, time.Date(2026, 12, 6, 2, 0, 0, 0, time.Local))
	if rec2.Saved != 1 || len(pruned) != 0 {
		t.Fatalf("AutoRollback active: rec=%+v pruned=%v, want saved=1 and pruned=empty", rec2, pruned)
	}

	// Active health failure skips pruning even when state has no LastFailure/AutoRollback.
	if err := s.manager.UpdateState("app", func(st *stack.State) *stack.State {
		st.AutoRollback = nil
		return st
	}); err != nil {
		t.Fatal(err)
	}
	s.health.mu.Lock()
	s.health.stacks["app"] = &stackHealthState{unhealthyChecks: 1}
	s.health.mu.Unlock()
	s.rpSched.auto = rpRunRecord{}
	rec3 := s.runDailyRestorePointsPass(history.ByAutomatic, time.Date(2026, 12, 7, 2, 0, 0, 0, time.Local))
	if rec3.Saved != 1 || len(pruned) != 0 {
		t.Fatalf("health failure active: rec=%+v pruned=%v, want saved=1 and pruned=empty", rec3, pruned)
	}
}

func TestHealthRecoveryPinsUpdateSnapshotOncePerEpisode(t *testing.T) {
	stubZFSSafetyHooks(t)
	srv, _ := newRecoveryTestServer(t)

	now := time.Now()
	preSnap := fmt.Sprintf("zroot/containers/radarr@fjord-update-%d", now.Add(-time.Hour).Unix())
	if err := srv.manager.UpdateState("radarr", func(st *stack.State) *stack.State {
		st.Dataset = "zroot/containers/radarr"
		st.UpdateSnapshot = preSnap
		return st
	}); err != nil {
		t.Fatal(err)
	}

	var pinned []string
	setSnapshotKeepFn = func(_ context.Context, ds, snap, stackName string, keep bool) error {
		pinned = append(pinned, fmt.Sprintf("%s|%s|%s|%v", ds, snap, stackName, keep))
		return nil
	}

	full, _ := srv.manager.Get("radarr")
	crashed := engine.StackStatus{
		State: "partial",
		Containers: []engine.ContainerStatus{{
			Name: "radarr_1", Service: "radarr", State: "crashed",
			Detail: "the app keeps crashing: database migration failed",
		}},
	}
	srv.observeStackHealth(full, crashed, now)
	srv.observeStackHealth(full, crashed, now.Add(30*time.Second))

	if len(pinned) != 1 || pinned[0] != "zroot/containers/radarr|"+preSnap+"|radarr|true" {
		t.Fatalf("pinned = %v, want single pin for %s", pinned, preSnap)
	}
	if !srv.health.hasActiveFailure("radarr") {
		t.Fatal("expected hasActiveFailure to be true while unhealthy")
	}
	if !srv.shouldSkipSnapshotPrune("radarr", full.State) {
		t.Fatal("expected shouldSkipSnapshotPrune to be true while health failure is active")
	}

	// Recovering to healthy clears active failure and re-arms episode pinning.
	healthy := engine.StackStatus{
		State:      "running",
		Containers: []engine.ContainerStatus{{Name: "radarr_1", Service: "radarr", State: "running"}},
	}
	full, _ = srv.manager.Get("radarr")
	srv.observeStackHealth(full, healthy, now.Add(time.Minute))
	if srv.health.hasActiveFailure("radarr") {
		t.Fatal("expected hasActiveFailure to be false after recovery")
	}
}

func TestAdoptedStackDatasetResolvedByTag(t *testing.T) {
	stubZFSSafetyHooks(t)
	root := t.TempDir()
	s := &server{
		manager:   stack.NewManager(root + "/stacks"),
		fjordRoot: root,
		hist:      history.New(root),
		rpSched:   newRPScheduleState(root),
		backends:  map[string]engine.Backend{"podman": &stubUpdateBackend{Backend: engine.Unavailable("podman")}},
		defEngine: "podman",
	}

	if err := s.manager.Save(&stack.Stack{
		Name:    "adopted",
		Compose: "services:\n  web:\n    image: ghcr.io/example/adopted:1.0\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.UpdateState("adopted", func(*stack.State) *stack.State {
		return &stack.State{
			SchemaVersion:      1,
			DesiredState:       "running",
			Engine:             "podman",
			Dataset:            "", // intentionally empty, resolved via ZFS fjord:stack tag
			RestorePointPolicy: "daily",
		}
	}); err != nil {
		t.Fatal(err)
	}

	const taggedDS = "zroot/containers/adopted"
	liveDatasetByTagFn = func(_ context.Context, name string) (string, bool) {
		if name == "adopted" {
			return taggedDS, true
		}
		return "", false
	}

	ready, daily, total := s.restorePointCounts()
	if ready != 1 || daily != 1 || total != 1 {
		t.Fatalf("restorePointCounts = (%d,%d,%d), want (1,1,1)", ready, daily, total)
	}

	var dailySnapped []string
	var updateSnapped []string
	snapshotScheduledFn = func(_ context.Context, ds string, at time.Time, _ ...string) (string, error) {
		dailySnapped = append(dailySnapped, ds)
		return fmt.Sprintf("%s@%s%d", ds, dataset.ScheduledSnapPrefix, at.Unix()), nil
	}
	snapshotBeforeUpdateFn = func(_ context.Context, ds string, _ time.Time, _ int, _ ...string) (string, error) {
		updateSnapped = append(updateSnapped, ds)
		return ds + "@fjord-update-1", nil
	}
	pruneAutomaticSnapshotsFn = func(context.Context, string, time.Duration, time.Time) (int, error) { return 0, nil }

	rec := s.runDailyRestorePointsPass(history.ByAutomatic, time.Date(2026, 12, 5, 2, 0, 0, 0, time.Local))
	if rec.Saved != 1 || !slices.Equal(dailySnapped, []string{taggedDS}) {
		t.Fatalf("daily pass on tag-resolved stack: rec=%+v snapped=%v", rec, dailySnapped)
	}

	st, err := s.manager.Get("adopted")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.snapshotBeforeUpdate(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(updateSnapped, []string{taggedDS}) {
		t.Fatalf("snapshotBeforeUpdate snapped=%v, want [%s]", updateSnapped, taggedDS)
	}
}

func TestStackRestoreAppOnlyRejectsNonUpdateSnapshot(t *testing.T) {
	stubZFSSafetyHooks(t)
	root := t.TempDir()
	s := &server{
		manager:   stack.NewManager(root + "/stacks"),
		fjordRoot: root,
		rpSched:   newRPScheduleState(root),
	}
	if err := s.manager.Save(&stack.Stack{Name: "app", Compose: "services:\n  web:\n    image: x\n"}); err != nil {
		t.Fatal(err)
	}
	_ = s.manager.UpdateState("app", func(*stack.State) *stack.State {
		return &stack.State{
			SchemaVersion: 1,
			DesiredState:  "running",
			Dataset:       "zroot/containers/app",
			Rollback:      map[string]stack.RollbackImage{"web": {Ref: "x:1", Digest: "sha256:abc"}},
		}
	})
	listSnapshotsFn = func(_ context.Context, ds string, _ bool) ([]dataset.SnapInfo, error) {
		return []dataset.SnapInfo{
			{Name: ds + "@fjord-scheduled-1", Kind: "scheduled"},
			{Name: ds + "@fjord-manual-2", Kind: "manual"},
		}, nil
	}

	for _, snap := range []string{"zroot/containers/app@fjord-scheduled-1", "zroot/containers/app@fjord-manual-2"} {
		rec := httptest.NewRecorder()
		body := fmt.Sprintf(`{"mode":"app","snapshot":%q}`, snap)
		s.stackRestore(rec, httptest.NewRequest(http.MethodPost, "/api/stacks/app/restore", strings.NewReader(body)), "app")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("mode=app on %s: got %d, want 400", snap, rec.Code)
		}
	}
}

func TestSnapshotBeforeUpdateOffClearsStaleUpdateSnapshot(t *testing.T) {
	stubZFSSafetyHooks(t)
	root := t.TempDir()
	s := &server{
		manager:   stack.NewManager(root + "/stacks"),
		fjordRoot: root,
		rpSched:   newRPScheduleState(root),
	}
	if err := s.manager.Save(&stack.Stack{
		Name:    "app",
		Compose: "services:\n  web:\n    image: ghcr.io/example/app:1.0\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.UpdateState("app", func(*stack.State) *stack.State {
		return &stack.State{
			SchemaVersion:      1,
			DesiredState:       "running",
			Engine:             "podman",
			Dataset:            "zroot/containers/app",
			RestorePointPolicy: rpPolicyOff,
			UpdateSnapshot:     "zroot/containers/app@fjord-update-1795774600",
		}
	}); err != nil {
		t.Fatal(err)
	}
	st, err := s.manager.Get("app")
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := s.snapshotBeforeUpdate(context.Background(), st); err != nil || msg != "" {
		t.Fatalf("snapshotBeforeUpdate = (%q, %v), want empty/nil", msg, err)
	}
	if st.State.UpdateSnapshot != "" {
		t.Fatalf("in-memory UpdateSnapshot = %q, want empty", st.State.UpdateSnapshot)
	}
	persisted, err := s.manager.LoadState("app")
	if err != nil {
		t.Fatal(err)
	}
	if persisted.UpdateSnapshot != "" {
		t.Fatalf("persisted UpdateSnapshot = %q, want empty", persisted.UpdateSnapshot)
	}
}

func TestHealthRecoveryIgnoresWeekOldUpdateSnapshot(t *testing.T) {
	stubZFSSafetyHooks(t)
	srv, _ := newRecoveryTestServer(t)

	now := time.Now()
	staleSnap := fmt.Sprintf("zroot/containers/radarr@fjord-update-%d", now.Add(-7*24*time.Hour).Unix())
	if err := srv.manager.UpdateState("radarr", func(st *stack.State) *stack.State {
		st.Dataset = "zroot/containers/radarr"
		st.UpdateSnapshot = staleSnap
		return st
	}); err != nil {
		t.Fatal(err)
	}

	var pinned []string
	setSnapshotKeepFn = func(_ context.Context, ds, snap, stackName string, keep bool) error {
		pinned = append(pinned, fmt.Sprintf("%s|%s|%s|%v", ds, snap, stackName, keep))
		return nil
	}

	full, _ := srv.manager.Get("radarr")
	crashed := engine.StackStatus{
		State: "partial",
		Containers: []engine.ContainerStatus{{
			Name: "radarr_1", Service: "radarr", State: "crashed",
			Detail: "the app keeps crashing: database migration failed",
		}},
	}
	srv.observeStackHealth(full, crashed, now)
	srv.observeStackHealth(full, crashed, now.Add(30*time.Second))

	if len(pinned) != 0 {
		t.Fatalf("week-old update snapshot should not be pinned, got %v", pinned)
	}
	if !srv.health.hasActiveFailure("radarr") {
		t.Fatal("expected hasActiveFailure to be true while unhealthy")
	}
	if !srv.shouldSkipSnapshotPrune("radarr", full.State) {
		t.Fatal("expected shouldSkipSnapshotPrune to stay true while unhealthy")
	}
}
