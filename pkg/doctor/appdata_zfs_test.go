package doctor

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/dataset"
)

func stubAppDataZFSHooks(t *testing.T, hasZFS bool, pool string, planFn func(string) dataset.LocationPlan, createFn func(string) (string, error)) {
	t.Helper()
	oldHas := appDataHasZFS
	oldPlan := appDataPlanLoc
	oldCreate := appDataCreateLoc
	oldPool := appDataFirstPool

	appDataHasZFS = func(context.Context) bool { return hasZFS }
	appDataFirstPool = func(context.Context) string { return pool }
	appDataPlanLoc = func(_ context.Context, loc string) dataset.LocationPlan {
		return planFn(loc)
	}
	appDataCreateLoc = func(_ context.Context, loc string) (string, error) {
		return createFn(loc)
	}
	t.Cleanup(func() {
		appDataHasZFS = oldHas
		appDataPlanLoc = oldPlan
		appDataCreateLoc = oldCreate
		appDataFirstPool = oldPool
	})
}

func TestAppDataZFSCheck(t *testing.T) {
	ctx := context.Background()

	t.Run("omitted on non-ZFS host", func(t *testing.T) {
		stubAppDataZFSHooks(t, false, "", nil, nil)
		if _, ok := appDataZFSCheck(ctx, "/containers"); ok {
			t.Fatal("expected check to be omitted when ZFS is unavailable")
		}
	})

	t.Run("omitted when location empty", func(t *testing.T) {
		stubAppDataZFSHooks(t, true, "zroot", nil, nil)
		if _, ok := appDataZFSCheck(ctx, ""); ok {
			t.Fatal("expected check to be omitted when AppData is empty")
		}
	})

	t.Run("already a ZFS dataset returns OK", func(t *testing.T) {
		stubAppDataZFSHooks(t, true, "zroot",
			func(loc string) dataset.LocationPlan {
				return dataset.LocationPlan{Path: loc, Dataset: "zroot/containers", AlreadyDataset: true}
			},
			nil,
		)
		chk, ok := appDataZFSCheck(ctx, "/containers")
		if !ok {
			t.Fatal("expected check")
		}
		if chk.ID != "app-data-zfs" || !chk.Optional || !chk.HostOnly || chk.Group != "extras" {
			t.Fatalf("unexpected check metadata: %+v", chk)
		}
		st, detail := chk.Probe(ctx)
		if st != OK || !strings.Contains(detail, "zroot/containers") {
			t.Fatalf("Probe() = (%v, %q), want (ok, containing zroot/containers)", st, detail)
		}
	})

	t.Run("creatable plain folder warns with installer", func(t *testing.T) {
		var created string
		stubAppDataZFSHooks(t, true, "zroot",
			func(loc string) dataset.LocationPlan {
				return dataset.LocationPlan{Path: loc, Dataset: "zroot/containers", Creatable: true}
			},
			func(loc string) (string, error) {
				created = loc
				return "zroot/containers", nil
			},
		)
		chk, ok := appDataZFSCheck(ctx, "/containers")
		if !ok {
			t.Fatal("expected check")
		}
		if chk.Install == nil || chk.Action != "Create ZFS dataset" {
			t.Fatalf("expected Install and Action for creatable location, got action=%q install=%v", chk.Action, chk.Install != nil)
		}
		if chk.Fix != "zfs create -o mountpoint=/containers zroot/containers" {
			t.Fatalf("Fix = %q", chk.Fix)
		}
		st, detail := chk.Probe(ctx)
		if st != Warn || !strings.Contains(detail, "zroot/containers") {
			t.Fatalf("Probe() = (%v, %q)", st, detail)
		}
		var buf bytes.Buffer
		if err := chk.Install(ctx, &buf); err != nil {
			t.Fatalf("Install() error = %v", err)
		}
		if created != "/containers" || !strings.Contains(buf.String(), "zroot/containers") {
			t.Fatalf("Install() created=%q out=%q", created, buf.String())
		}
	})

	t.Run("non-empty plain folder warns without installer and gives copy-and-swap fix", func(t *testing.T) {
		stubAppDataZFSHooks(t, true, "tank",
			func(loc string) dataset.LocationPlan {
				return dataset.LocationPlan{Path: loc, Reason: "/containers already has files in it"}
			},
			nil,
		)
		chk, ok := appDataZFSCheck(ctx, "/containers")
		if !ok {
			t.Fatal("expected check")
		}
		if chk.Install != nil {
			t.Fatal("expected Install to be nil for non-empty folder")
		}
		for _, want := range []string{
			"zfs create -o mountpoint=/containers.zfs-new tank/containers",
			"cp -a /containers/. /containers.zfs-new/",
			"mv /containers /containers.pre-zfs",
			"zfs set mountpoint=/containers tank/containers",
		} {
			if !strings.Contains(chk.Fix, want) {
				t.Errorf("Fix missing %q:\n%s", want, chk.Fix)
			}
		}
		st, detail := chk.Probe(ctx)
		if st != Warn || !strings.Contains(detail, "already has files") {
			t.Fatalf("Probe() = (%v, %q)", st, detail)
		}
	})

	t.Run("existing /containers dataset is not overwritten", func(t *testing.T) {
		stubAppDataZFSHooks(t, true, "zfast",
			func(loc string) dataset.LocationPlan {
				if loc == "/containers" {
					return dataset.LocationPlan{Path: loc, Dataset: "zfast/containers", AlreadyDataset: true}
				}
				return dataset.LocationPlan{Path: loc, Reason: "plain folder under /var/db"}
			},
			nil,
		)
		chk, ok := appDataZFSCheck(ctx, "/var/db/fjord/containers")
		if !ok {
			t.Fatal("expected check")
		}
		if chk.Fix != "" {
			t.Fatalf("expected empty Fix when /containers is already a ZFS dataset, got %q", chk.Fix)
		}
		st, detail := chk.Probe(ctx)
		if st != Warn || !strings.Contains(detail, "zfast/containers") {
			t.Fatalf("Probe() = (%v, %q)", st, detail)
		}
	})
}
