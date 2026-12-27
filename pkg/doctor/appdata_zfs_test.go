package doctor

import (
	"bytes"
	"context"
	"io"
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

	t.Run("non-ZFS host stays lazy on build and returns OK on probe", func(t *testing.T) {
		hasCalls := 0
		planCalls := 0
		oldHas := appDataHasZFS
		oldPlan := appDataPlanLoc
		oldPool := appDataFirstPool
		appDataHasZFS = func(context.Context) bool { hasCalls++; return false }
		appDataPlanLoc = func(context.Context, string) dataset.LocationPlan { planCalls++; return dataset.LocationPlan{} }
		appDataFirstPool = func(context.Context) string { return "" }
		t.Cleanup(func() {
			appDataHasZFS = oldHas
			appDataPlanLoc = oldPlan
			appDataFirstPool = oldPool
		})

		chk, ok := appDataZFSCheck("/containers")
		if !ok {
			t.Fatal("expected lazy check to be registered when AppData is non-empty")
		}
		if hasCalls != 0 || planCalls != 0 {
			t.Fatalf("appDataZFSCheck eagerly called ZFS hooks (has=%d plan=%d)", hasCalls, planCalls)
		}
		st, _ := chk.Probe(ctx)
		if st != OK {
			t.Fatalf("Probe() on non-ZFS host = %v, want OK", st)
		}
		if planCalls != 0 {
			t.Fatalf("expected zero PlanLocation calls when HasZFS is false, got %d", planCalls)
		}
		if chk.FixFunc() != "" {
			t.Fatalf("FixFunc() on non-ZFS host = %q, want empty", chk.FixFunc())
		}
		if !chk.Installed() {
			t.Fatal("Installed() on non-ZFS host = false, want true (not installable)")
		}
	})

	t.Run("omitted when location empty", func(t *testing.T) {
		stubAppDataZFSHooks(t, true, "zroot", nil, nil)
		if _, ok := appDataZFSCheck(""); ok {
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
		chk, ok := appDataZFSCheck("/containers")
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
		chk, ok := appDataZFSCheck("/containers")
		if !ok {
			t.Fatal("expected check")
		}
		if chk.Install == nil || chk.Action != "Create ZFS dataset" {
			t.Fatalf("expected Install and Action for creatable location, got action=%q install=%v", chk.Action, chk.Install != nil)
		}
		st, detail := chk.Probe(ctx)
		if st != Warn || !strings.Contains(detail, "zroot/containers") {
			t.Fatalf("Probe() = (%v, %q)", st, detail)
		}
		if gotFix := chk.FixFunc(); gotFix != "zfs create -o mountpoint=/containers zroot/containers" {
			t.Fatalf("FixFunc() = %q", gotFix)
		}
		if chk.Installed() {
			t.Fatal("Installed() = true for creatable location, want false")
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
		chk, ok := appDataZFSCheck("/containers")
		if !ok {
			t.Fatal("expected check")
		}
		st, detail := chk.Probe(ctx)
		if st != Warn || !strings.Contains(detail, "already has files") {
			t.Fatalf("Probe() = (%v, %q)", st, detail)
		}
		if !chk.Installed() {
			t.Fatal("expected Installed()=true (not installable) for non-empty folder")
		}
		if err := chk.Install(ctx, io.Discard); err == nil {
			t.Fatal("expected Install() to refuse non-creatable folder")
		}
		fix := chk.FixFunc()
		for _, want := range []string{
			"zfs create -o mountpoint=/containers.zfs-new tank/containers",
			"cp -a /containers/. /containers.zfs-new/",
			"mv /containers /containers.pre-zfs",
			"zfs set mountpoint=/containers tank/containers",
		} {
			if !strings.Contains(fix, want) {
				t.Errorf("FixFunc() missing %q:\n%s", want, fix)
			}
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
		chk, ok := appDataZFSCheck("/var/db/fjord/containers")
		if !ok {
			t.Fatal("expected check")
		}
		st, detail := chk.Probe(ctx)
		if st != Warn || !strings.Contains(detail, "zfast/containers") {
			t.Fatalf("Probe() = (%v, %q)", st, detail)
		}
		if fix := chk.FixFunc(); fix != "" {
			t.Fatalf("expected empty FixFunc() when /containers is already a ZFS dataset, got %q", fix)
		}
	})
}

func TestRunOneUnrelatedCheckSpawnsZeroZFS(t *testing.T) {
	oldHas := appDataHasZFS
	oldPlan := appDataPlanLoc
	oldPool := appDataFirstPool
	t.Cleanup(func() {
		appDataHasZFS = oldHas
		appDataPlanLoc = oldPlan
		appDataFirstPool = oldPool
	})
	zfsCalls := 0
	appDataHasZFS = func(context.Context) bool { zfsCalls++; return true }
	appDataPlanLoc = func(context.Context, string) dataset.LocationPlan { zfsCalls++; return dataset.LocationPlan{} }
	appDataFirstPool = func(context.Context) string { zfsCalls++; return "zroot" }

	if _, ok := RunOne(context.Background(), Config{Engines: []string{"podman"}, AppData: "/containers"}, "podman"); !ok {
		t.Fatal("expected podman check to exist")
	}
	if zfsCalls != 0 {
		t.Fatalf("RunOne(podman) invoked ZFS hooks %d times, want 0", zfsCalls)
	}
}
