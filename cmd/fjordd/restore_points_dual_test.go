package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

type stubJailStorageBackend struct {
	engine.Backend
	engine.PersistentJailer
	rootDataset string
}

func (b stubJailStorageBackend) JailStorage(_ context.Context, _ string) (*engine.JailStorage, error) {
	return &engine.JailStorage{Dataset: b.rootDataset}, nil
}

func TestStackRestorePrechecksCompanionDatasetClones(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	st := &stack.Stack{
		Name:    "devbox",
		Compose: "services:\n  devbox:\n    image: example:latest\n",
	}
	if err := mgr.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("devbox", &stack.State{
		Engine:         "podman",
		PersistentJail: true,
		DesiredState:   "stopped",
		Dataset:        "zroot/containers/devbox",
	}); err != nil {
		t.Fatal(err)
	}

	s := &server{
		manager:   mgr,
		fjordRoot: root,
		backends: map[string]engine.Backend{
			"podman": stubJailStorageBackend{
				Backend:     engine.Unavailable("podman"),
				rootDataset: "zroot/podman/jails/devbox",
			},
		},
	}

	oldExists, oldNewer, oldRollback := snapshotExistsFn, newerSnapshotsFn, rollbackDatasetFn
	oldOwned, oldListSnaps := datasetOwnedFn, listSnapshotsFn
	t.Cleanup(func() {
		snapshotExistsFn, newerSnapshotsFn, rollbackDatasetFn = oldExists, oldNewer, oldRollback
		datasetOwnedFn, listSnapshotsFn = oldOwned, oldListSnaps
	})

	datasetOwnedFn = func(_ context.Context, ds, name string) error {
		if ds == "zroot/containers/devbox" && name == "devbox" {
			return nil
		}
		return os.ErrNotExist
	}
	listSnapshotsFn = func(_ context.Context, _ string, _ bool) ([]dataset.SnapInfo, error) { return nil, nil }
	snapshotExistsFn = func(_ context.Context, snap string) bool {
		return snap == "zroot/containers/devbox@fjord-manual-100"
	}
	newerSnapshotsFn = func(_ context.Context, ds, _ string) ([]dataset.SnapInfo, error) {
		if ds == "zroot/containers/devbox" {
			return []dataset.SnapInfo{{
				Name:   "zroot/containers/devbox@fjord-manual-200",
				Clones: []string{"zroot/containers/devbox.kept-2026"},
			}}, nil
		}
		return nil, nil
	}
	var rolledBack []string
	rollbackDatasetFn = func(_ context.Context, ds, snap string) error {
		rolledBack = append(rolledBack, ds+":"+snap)
		return nil
	}

	req := httptest.NewRequest(http.MethodPost, "/api/stacks/devbox/restore",
		strings.NewReader(`{"mode":"both","snapshot":"zroot/podman/jails/devbox@fjord-manual-100","keepCopy":false}`))
	rec := httptest.NewRecorder()
	s.stackRestore(rec, req, "devbox")

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when companion dataset rollback is blocked by clone, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(rolledBack) != 0 {
		t.Fatalf("primary dataset must not be rolled back when companion is blocked: %v", rolledBack)
	}
}

func TestSweepAutomaticSnapshotsPrunesCompanionDataset(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(root, 0o755)
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	st := &stack.Stack{
		Name:    "devbox",
		Compose: "services:\n  devbox:\n    image: example:latest\n",
	}
	if err := mgr.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("devbox", &stack.State{
		Engine:         "podman",
		PersistentJail: true,
		DesiredState:   "running",
		Dataset:        "zroot/containers/devbox",
	}); err != nil {
		t.Fatal(err)
	}

	s := &server{
		manager:   mgr,
		fjordRoot: root,
		backends: map[string]engine.Backend{
			"podman": stubJailStorageBackend{
				Backend:     engine.Unavailable("podman"),
				rootDataset: "zroot/podman/jails/devbox",
			},
		},
	}

	oldPrune, oldOwned := pruneAutomaticSnapshotsFn, datasetOwnedFn
	t.Cleanup(func() {
		pruneAutomaticSnapshotsFn, datasetOwnedFn = oldPrune, oldOwned
	})
	datasetOwnedFn = func(_ context.Context, ds, name string) error {
		if ds == "zroot/containers/devbox" && name == "devbox" {
			return nil
		}
		return os.ErrNotExist
	}
	var pruned []string
	pruneAutomaticSnapshotsFn = func(_ context.Context, ds string, _ time.Duration, _ time.Time) (int, error) {
		pruned = append(pruned, ds)
		return 1, nil
	}

	s.sweepAutomaticSnapshots(context.Background(), time.Now().UTC())
	if len(pruned) != 2 || pruned[0] != "zroot/podman/jails/devbox" || pruned[1] != "zroot/containers/devbox" {
		t.Fatalf("expected both rootfs and companion datasets pruned, got %v", pruned)
	}
}
