package doctor

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/daemonless/fjord/pkg/dataset"
)

var (
	appDataHasZFS    = dataset.HasZFS
	appDataPlanLoc   = dataset.PlanLocation
	appDataCreateLoc = dataset.CreateLocation
	appDataFirstPool = dataset.FirstPool
)

func appDataZFSFix(ctx context.Context, loc string, plan dataset.LocationPlan) string {
	clean := filepath.Clean(strings.TrimSpace(loc))
	pool := appDataFirstPool(ctx)
	if pool == "" {
		pool = "zroot"
	}
	if plan.Creatable && plan.Dataset != "" {
		if plan.KeepExistingDir {
			return fmt.Sprintf("zfs create -o canmount=off -o mountpoint=%s %s", clean, plan.Dataset)
		}
		return fmt.Sprintf("zfs create -o mountpoint=%s %s", clean, plan.Dataset)
	}
	topLevel := strings.Count(clean, "/") == 1 && clean != "/"
	ds := plan.Dataset
	if ds == "" {
		base := filepath.Base(clean)
		if base == "" || base == "." || base == "/" {
			base = "containers"
		}
		ds = pool + "/" + base
	}
	if topLevel && strings.Contains(plan.Reason, "already has files") {
		return fmt.Sprintf(
			"# Stop apps using %s first, then move it onto its own ZFS dataset:\nzfs create -o mountpoint=%s.zfs-new %s\ncp -a %s/. %s.zfs-new/\nmv %s %s.pre-zfs\nzfs set mountpoint=%s %s\n# Verify apps start cleanly, then remove %s.pre-zfs",
			clean, clean, ds, clean, clean, clean, clean, clean, ds, clean,
		)
	}
	if clean != "/containers" {
		if cPlan := appDataPlanLoc(ctx, "/containers"); cPlan.AlreadyDataset && cPlan.Dataset != "" {
			return ""
		}
	}
	if clean == "/containers" {
		return fmt.Sprintf("# Stop apps using /containers first, then move it onto its own ZFS dataset:\nzfs create -o mountpoint=/containers.zfs-new %s/containers\ncp -a /containers/. /containers.zfs-new/\nmv /containers /containers.pre-zfs\nzfs set mountpoint=/containers %s/containers\n# Verify apps start cleanly, then remove /containers.pre-zfs", pool, pool)
	}
	return fmt.Sprintf("# For new apps only (existing data in %s stays where it is unless moved):\nzfs create -o mountpoint=/containers %s/containers", clean, pool)
}

func appDataZFSCheck(loc string) (Check, bool) {
	loc = strings.TrimSpace(loc)
	if loc == "" {
		return Check{}, false
	}
	var (
		mu     sync.Mutex
		probed bool
		hasZFS bool
		plan   dataset.LocationPlan
	)
	loadPlan := func(pctx context.Context) (bool, dataset.LocationPlan) {
		mu.Lock()
		defer mu.Unlock()
		if probed {
			return hasZFS, plan
		}
		hasZFS = appDataHasZFS(pctx)
		if hasZFS {
			plan = appDataPlanLoc(pctx, loc)
		}
		probed = true
		return hasZFS, plan
	}
	chk := Check{
		ID:       "app-data-zfs",
		Name:     "App data ZFS dataset",
		Group:    "extras",
		HostOnly: true,
		Optional: true,
		Action:   "Create ZFS dataset",
		Why:      "fjord only snapshots dedicated ZFS datasets so a restore never touches the OS root. Putting your default App data folder on its own ZFS dataset gives every new app automatic restore points.",
		Probe: func(pctx context.Context) (Status, string) {
			z, p := loadPlan(pctx)
			if !z {
				return OK, "ZFS is not in use on this host"
			}
			if p.AlreadyDataset {
				return OK, fmt.Sprintf("%s (%s)", loc, p.Dataset)
			}
			if p.Creatable {
				return Warn, fmt.Sprintf("%s is a plain folder on the OS root dataset; create %s so new apps get ZFS restore points", loc, p.Dataset)
			}
			if filepath.Clean(loc) != "/containers" {
				if cPlan := appDataPlanLoc(pctx, "/containers"); cPlan.AlreadyDataset && cPlan.Dataset != "" {
					return Warn, fmt.Sprintf("%s is a plain folder; /containers is already on ZFS dataset %s (choose /containers in Settings -> Storage for new apps)", loc, cPlan.Dataset)
				}
			}
			if p.Reason != "" {
				return Warn, fmt.Sprintf("%s is a plain folder (%s); move it to a ZFS dataset so new apps get restore points", loc, p.Reason)
			}
			return Warn, fmt.Sprintf("%s is a plain folder; move it to a ZFS dataset so new apps get restore points", loc)
		},
		FixFunc: func() string {
			z, p := loadPlan(context.Background())
			if !z {
				return ""
			}
			return appDataZFSFix(context.Background(), loc, p)
		},
		Installed: func() bool {
			z, p := loadPlan(context.Background())
			return !z || !p.Creatable
		},
		Install: func(ictx context.Context, w io.Writer) error {
			z, p := loadPlan(ictx)
			if !z {
				return fmt.Errorf("ZFS is not available on this host")
			}
			if !p.Creatable {
				if p.Reason != "" {
					return fmt.Errorf("cannot create ZFS dataset at %s: %s", loc, p.Reason)
				}
				return fmt.Errorf("cannot create ZFS dataset at %s", loc)
			}
			ds, err := appDataCreateLoc(ictx, loc)
			if err != nil {
				return err
			}
			fmt.Fprintf(w, "Created ZFS dataset %s at %s\n", ds, loc)
			return nil
		},
	}
	return chk, true
}
