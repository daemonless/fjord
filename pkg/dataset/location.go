package dataset

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LocationPlan describes whether dir is already a dedicated ZFS dataset or can
// be created and mounted as one on this host.
type LocationPlan struct {
	Path            string
	Dataset         string
	Pool            string
	PoolLocked      bool
	KeepExistingDir bool
	AlreadyDataset  bool
	Creatable       bool
	Reason          string
}

// PoolInfo describes one top-level ZFS pool available on this host.
type PoolInfo struct {
	Name           string `json:"name"`
	Mountpoint     string `json:"mountpoint,omitempty"`
	AvailableBytes int64  `json:"availableBytes,omitempty"`
}

type fsRow struct {
	name       string
	mountpoint string
	canmount   string
	mounted    string
}

// checkMountDir reports an error reason when dir already exists on disk and is
// unsuitable as a fresh ZFS mountpoint (not a directory, symlink, or non-empty).
var checkMountDir = defaultCheckMountDir

func defaultCheckMountDir(dir string) string {
	fi, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("cannot inspect %s: %v", dir, err)
	}
	if !fi.Mode().IsDir() {
		return dir + " exists and is not a folder"
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Sprintf("cannot read %s: %v", dir, err)
	}
	if len(entries) > 0 {
		return dir + " already has files in it"
	}
	return ""
}

func validLocationComponent(s string) bool {
	if s == "" || s == "." || s == ".." || s[0] == '-' || s[0] == '.' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

func listFilesystems(ctx context.Context) ([]fsRow, error) {
	if inv := inventoryFromContext(ctx); inv != nil {
		if !inv.hasZFS {
			return nil, fmt.Errorf("zfs not available")
		}
		return inv.rows, nil
	}
	out, err := run(ctx, "list", "-H", "-o", "name,mountpoint,canmount,mounted", "-t", "filesystem")
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		if out3, err3 := run(ctx, "list", "-H", "-o", "name,mountpoint,canmount", "-t", "filesystem"); err3 == nil && len(strings.TrimSpace(string(out3))) > 0 {
			out, err = out3, nil
		} else if out2, err2 := run(ctx, "list", "-H", "-o", "name,mountpoint", "-t", "filesystem"); err2 == nil {
			out, err = out2, nil
		}
	}
	if err != nil {
		return nil, err
	}
	var rows []fsRow
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 2 {
			continue
		}
		cm := "on"
		if len(f) >= 3 && strings.TrimSpace(f[2]) != "" {
			cm = strings.TrimSpace(f[2])
		}
		mtd := "yes"
		if cm == "off" {
			mtd = "no"
		}
		if len(f) >= 4 && strings.TrimSpace(f[3]) != "" {
			mtd = strings.TrimSpace(f[3])
		}
		rows = append(rows, fsRow{
			name:       strings.TrimSpace(f[0]),
			mountpoint: strings.TrimSpace(f[1]),
			canmount:   cm,
			mounted:    mtd,
		})
	}
	return rows, nil
}

func rawMountpoint(r fsRow) string {
	switch r.mountpoint {
	case "", "none", "legacy", "-":
		return ""
	}
	return filepath.Clean(r.mountpoint)
}

func configuredMountpoint(r fsRow) string {
	if r.canmount == "off" {
		return ""
	}
	return rawMountpoint(r)
}

func usableMountpoint(r fsRow) string {
	if r.mounted != "yes" {
		return ""
	}
	return configuredMountpoint(r)
}

// LocationDatasetAt names the ZFS parent dataset backing an App data location
// dir: either a mounted dataset at dir, or a canmount=off parent container
// dataset configured with mountpoint=dir so child <parent>/<stack> datasets
// inherit mountpoint=<dir>/<stack> with canmount=on. Unmounted canmount=on/noauto
// datasets (such as locked encrypted datasets) return ok=false.
func LocationDatasetAt(ctx context.Context, dir string) (name string, ok bool) {
	dir = filepath.Clean(dir)
	if dir == "" || dir == "/" {
		return "", false
	}
	rows, err := listFilesystems(ctx)
	if err != nil {
		return "", false
	}
	for _, r := range rows {
		if rawMountpoint(r) == dir && !IsBootEnv(r.name) && (r.mounted == "yes" || r.canmount == "off") {
			return r.name, true
		}
	}
	return "", false
}

// ListPools returns all top-level ZFS pools on this host with their usable
// mountpoint (when mounted) and free space in bytes.
func ListPools(ctx context.Context) []PoolInfo {
	rows, err := listFilesystems(ctx)
	if err != nil || len(rows) == 0 {
		return nil
	}
	inv := inventoryFromContext(ctx)
	seen := make(map[string]bool)
	var pools []PoolInfo
	for _, r := range rows {
		if r.name == "" || strings.Contains(r.name, "/") || seen[r.name] {
			continue
		}
		seen[r.name] = true
		p := PoolInfo{
			Name:       r.name,
			Mountpoint: usableMountpoint(r),
		}
		if inv != nil {
			if avail, aerr := inv.availableBytes(r.name); aerr == nil {
				p.AvailableBytes = avail
			}
		} else if avail, aerr := AvailableBytes(ctx, r.name); aerr == nil {
			p.AvailableBytes = avail
		}
		pools = append(pools, p)
	}
	return pools
}

// PlanLocation inspects ZFS filesystems and the local directory state to
// determine whether dir is already a dedicated non-boot-environment ZFS
// dataset or can be created cleanly as one.
func PlanLocation(ctx context.Context, dir string) LocationPlan {
	return PlanLocationInPool(ctx, dir, "")
}

// PlanLocationInPool works like PlanLocation, using preferredPool for top-level
// paths (such as /containers) when preferredPool is non-empty and dir does not
// already sit inside another mounted non-root ZFS dataset.
func PlanLocationInPool(ctx context.Context, dir, preferredPool string) LocationPlan {
	clean := filepath.Clean(strings.TrimSpace(dir))
	preferredPool = strings.TrimSpace(preferredPool)
	plan := LocationPlan{Path: clean}
	if clean == "" || !filepath.IsAbs(clean) || clean == "/" {
		plan.Reason = "App data location must be an absolute path other than /"
		return plan
	}

	rows, err := listFilesystems(ctx)
	if err != nil || len(rows) == 0 {
		plan.Reason = "ZFS is not available on this host"
		return plan
	}

	existing := make(map[string]fsRow, len(rows))
	var firstPool string
	var parent fsRow
	var parentMP string
	var unmountedParent fsRow
	var unmountedParentMP string

	for _, r := range rows {
		existing[r.name] = r
		if firstPool == "" && r.name != "" && !strings.Contains(r.name, "/") {
			firstPool = r.name
		}
		if rawMP := rawMountpoint(r); rawMP == clean {
			pool, _, _ := strings.Cut(r.name, "/")
			plan.Pool = pool
			plan.PoolLocked = true
			if IsBootEnv(r.name) {
				plan.Reason = clean + " sits on a ZFS boot environment"
				return plan
			}
			if r.mounted == "yes" || r.canmount == "off" {
				plan.Dataset = r.name
				plan.AlreadyDataset = true
				return plan
			}
			plan.Dataset = r.name
			plan.Reason = fmt.Sprintf("ZFS dataset %s at %s is not mounted", r.name, clean)
			return plan
		}
		cfgMP := configuredMountpoint(r)
		if cfgMP == "" {
			continue
		}
		if cfgMP == "/" || strings.HasPrefix(clean, cfgMP+"/") {
			if r.mounted == "yes" {
				if parentMP == "" || len(cfgMP) > len(parentMP) {
					parent = r
					parentMP = cfgMP
				}
			} else if unmountedParentMP == "" || len(cfgMP) > len(unmountedParentMP) {
				unmountedParent = r
				unmountedParentMP = cfgMP
			}
		}
	}
	if unmountedParentMP != "" && len(unmountedParentMP) > len(parentMP) {
		plan.Reason = fmt.Sprintf("parent ZFS dataset %s at %s is not mounted", unmountedParent.name, unmountedParentMP)
		return plan
	}
	if firstPool == "" && rows[0].name != "" {
		firstPool = strings.Split(rows[0].name, "/")[0]
	}

	var targetDS string
	if parentMP != "" && parentMP != "/" && !IsBootEnv(parent.name) {
		pool, _, _ := strings.Cut(parent.name, "/")
		plan.Pool = pool
		plan.PoolLocked = true
		rel := strings.TrimPrefix(clean, parentMP+"/")
		if !validLocationComponent(rel) {
			plan.Reason = "pick a folder directly inside " + parentMP + " (such as " + parentMP + "/containers)"
			return plan
		}
		targetDS = parent.name + "/" + rel
	} else {
		pool := firstPool
		if parent.name != "" {
			pool = strings.Split(parent.name, "/")[0]
		}
		if preferredPool != "" {
			if strings.Contains(preferredPool, "/") {
				plan.Reason = fmt.Sprintf("invalid ZFS pool name %q", preferredPool)
				return plan
			}
			if _, ok := existing[preferredPool]; !ok {
				plan.Reason = fmt.Sprintf("ZFS pool %q not found on this host", preferredPool)
				return plan
			}
			pool = preferredPool
		}
		if pool == "" {
			plan.Reason = "no ZFS pool found on this host"
			return plan
		}
		plan.Pool = pool
		plan.PoolLocked = false
		rel := strings.TrimPrefix(clean, "/")
		if !validLocationComponent(rel) {
			plan.Reason = "pick a top-level folder like /containers or a folder directly inside an existing ZFS dataset"
			return plan
		}
		targetDS = pool + "/" + rel
	}

	if !validDatasetName(targetDS) || IsBootEnv(targetDS) {
		plan.Reason = fmt.Sprintf("invalid target dataset %q", targetDS)
		return plan
	}
	if r, exists := existing[targetDS]; exists {
		if r.mountpoint != "" && r.mountpoint != "none" && r.mountpoint != "-" {
			plan.Reason = fmt.Sprintf("ZFS dataset %s already exists at %s", targetDS, r.mountpoint)
		} else {
			plan.Reason = fmt.Sprintf("ZFS dataset %s already exists", targetDS)
		}
		return plan
	}
	if why := checkMountDir(clean); why != "" {
		if strings.HasSuffix(why, "already has files in it") {
			plan.KeepExistingDir = true
		} else {
			plan.Reason = why
			return plan
		}
	}

	plan.Dataset = targetDS
	plan.Creatable = true
	return plan
}

// CreateLocation ensures dir is backed by its own dedicated ZFS dataset,
// creating and mounting it when needed. If dir is already a dedicated
// non-boot-environment ZFS dataset, CreateLocation returns its dataset name
// without modifying anything.
func CreateLocation(ctx context.Context, dir string) (string, error) {
	return CreateLocationInPool(ctx, dir, "")
}

// CreateLocationInPool works like CreateLocation, placing top-level mountpoints
// on preferredPool when non-empty. When dir already contains files on disk,
// the parent dataset is created with canmount=off so existing folders stay
// visible while every new child <dataset>/<stack> mounts at <dir>/<stack>.
func CreateLocationInPool(ctx context.Context, dir, preferredPool string) (string, error) {
	plan := PlanLocationInPool(ctx, dir, preferredPool)
	if plan.AlreadyDataset {
		return plan.Dataset, nil
	}
	if !plan.Creatable {
		if plan.Reason != "" {
			return "", errors.New(plan.Reason)
		}
		return "", fmt.Errorf("cannot create ZFS dataset for %s", dir)
	}
	if plan.KeepExistingDir {
		if _, err := run(ctx, "create", "-o", "canmount=off", "-o", "mountpoint="+plan.Path, plan.Dataset); err != nil {
			return "", fmt.Errorf("zfs create -o canmount=off -o mountpoint=%s %s: %w", plan.Path, plan.Dataset, err)
		}
		return plan.Dataset, nil
	}
	if _, err := run(ctx, "create", "-o", "mountpoint="+plan.Path, plan.Dataset); err != nil {
		return "", fmt.Errorf("zfs create -o mountpoint=%s %s: %w", plan.Path, plan.Dataset, err)
	}
	_ = os.Chmod(plan.Path, 0o755)
	return plan.Dataset, nil
}
