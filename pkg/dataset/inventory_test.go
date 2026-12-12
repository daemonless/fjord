package dataset

import (
	"context"
	"strings"
	"testing"
)

func TestWithInventoryBatchesLookups(t *testing.T) {
	f := &fake{answers: map[string]string{
		"list -H -p -o name,mountpoint,canmount,mounted,available," + Tag + "," + PropKeptKind + " -t filesystem": strings.Join([]string{
			"zroot\tnone\toff\tno\t10737418240\t-\t-",
			"zroot/ROOT/default\t/\ton\tyes\t10737418240\t-\t-",
			"zroot/containers\t/containers\ton\tyes\t10737418240\t-\t-",
			"zroot/containers/radarr\t/containers/radarr\ton\tyes\t10737418240\tradarr\t-",
			"zroot/containers/radarr/child\t/containers/radarr/child\ton\tyes\t10737418240\tradarr\t-",
			"zroot/containers/radarr.kept-1\t/containers/radarr.kept-1\ton\tyes\t10737418240\tradarr\trestore",
			"zroot/unmounted\t/unmounted\tnoauto\tno\t10737418240\t-\t-",
		}, "\n") + "\n",
		"get -H -t filesystem -o name,value,source " + Tag: strings.Join([]string{
			"zroot/containers/radarr\tradarr\tlocal",
			"zroot/containers/radarr/child\tradarr\tinherited from zroot/containers/radarr",
			"zroot/containers/radarr.kept-1\tradarr\tlocal",
		}, "\n") + "\n",
	}}
	f.install(t)

	ctx := WithInventory(context.Background())
	if len(f.ran) != 2 {
		t.Fatalf("expected 2 zfs calls (list + tag sources), got %d: %v", len(f.ran), f.ran)
	}

	if !HasZFS(ctx) {
		t.Fatal("HasZFS = false, want true")
	}
	if got := FirstPool(ctx); got != "zroot" {
		t.Fatalf("FirstPool = %q, want zroot", got)
	}
	if ds, ok := At(ctx, "/containers"); !ok || ds != "zroot/containers" {
		t.Fatalf("At(/containers) = (%q, %v), want (zroot/containers, true)", ds, ok)
	}
	if ds, ok := At(ctx, "/unmounted"); ok || ds != "" {
		t.Fatalf("At(/unmounted) = (%q, %v), want empty/false for unmounted dataset", ds, ok)
	}
	if ds, ok := LiveByTag(ctx, "radarr"); !ok || ds != "zroot/containers/radarr" {
		t.Fatalf("LiveByTag(radarr) = (%q, %v), want (zroot/containers/radarr, true)", ds, ok)
	}
	if !Exists(ctx, "zroot/containers/radarr") {
		t.Fatal("Exists(zroot/containers/radarr) = false, want true")
	}
	if Exists(ctx, "zroot/containers/missing") {
		t.Fatal("Exists(zroot/containers/missing) = true, want false")
	}
	if mp := Mountpoint(ctx, "zroot/containers"); mp != "/containers" {
		t.Fatalf("Mountpoint(zroot/containers) = %q, want /containers", mp)
	}
	if mp := Mountpoint(ctx, "zroot/unmounted"); mp != "" {
		t.Fatalf("Mountpoint(zroot/unmounted) = %q, want empty", mp)
	}
	if avail, err := AvailableBytes(ctx, "zroot/containers"); err != nil || avail != 10737418240 {
		t.Fatalf("AvailableBytes = (%d, %v), want (10737418240, nil)", avail, err)
	}
	if _, err := AvailableBytes(ctx, "zroot/missing"); err == nil {
		t.Fatal("AvailableBytes(missing) succeeded, want error")
	}
	if plan := PlanLocation(ctx, "/containers"); !plan.AlreadyDataset || plan.Dataset != "zroot/containers" {
		t.Fatalf("PlanLocation(/containers) = %+v, want AlreadyDataset=true zroot/containers", plan)
	}

	if len(f.ran) != 2 {
		t.Fatalf("lookups spawned extra zfs calls (%d total): %v", len(f.ran), f.ran)
	}
}

func TestWithInventorySkipsTagSourcesWhenUntagged(t *testing.T) {
	f := &fake{answers: map[string]string{
		"list -H -p -o name,mountpoint,canmount,mounted,available," + Tag + "," + PropKeptKind + " -t filesystem": "zroot/containers\t/containers\ton\tyes\t10737418240\t-\t-\n",
	}}
	f.install(t)

	ctx := WithInventory(context.Background())
	if len(f.ran) != 1 {
		t.Fatalf("expected 1 zfs call when untagged, got %d: %v", len(f.ran), f.ran)
	}
	if _, ok := LiveByTag(ctx, "radarr"); ok {
		t.Fatal("LiveByTag should be false when untagged")
	}
	if len(f.ran) != 1 {
		t.Fatalf("LiveByTag spawned extra zfs call: %v", f.ran)
	}
}

func TestWithInventoryNoZFS(t *testing.T) {
	f := &fake{answers: map[string]string{
		"list": "ERR zfs: not found",
	}}
	f.install(t)

	ctx := WithInventory(context.Background())
	if HasZFS(ctx) {
		t.Fatal("HasZFS = true on host without zfs")
	}
	if FirstPool(ctx) != "" {
		t.Fatal("FirstPool non-empty on host without zfs")
	}
	if _, ok := At(ctx, "/containers"); ok {
		t.Fatal("At = true on host without zfs")
	}
	if len(f.ran) != 1 {
		t.Fatalf("expected 1 zfs call on no-ZFS host, got %d: %v", len(f.ran), f.ran)
	}
}

func TestHasZFSUsesPoolRootsOnly(t *testing.T) {
	f := &fake{answers: map[string]string{
		"list -H -d 0 -o name -t filesystem": "zroot\n",
	}}
	f.install(t)

	if !HasZFS(context.Background()) {
		t.Fatal("HasZFS = false, want true")
	}
	if len(f.ran) != 1 || f.ran[0] != "list -H -d 0 -o name -t filesystem" {
		t.Fatalf("unexpected HasZFS zfs invocation: %v", f.ran)
	}
}
