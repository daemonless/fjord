package dataset

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

type invKey struct{}

type invEntry struct {
	mountpoint string
	available  int64
	hasAvail   bool
}

// Inventory is a read-only point-in-time snapshot of ZFS filesystems attached
// to a context via WithInventory so request handlers that inspect many
// locations and stacks run one `zfs list` instead of dozens.
type Inventory struct {
	hasZFS    bool
	firstPool string
	rows      []fsRow
	byName    map[string]invEntry
	byMount   map[string]string
	liveByTag map[string]string
}

// WithInventory queries ZFS once for all filesystem metadata needed by
// HasZFS, FirstPool, At, PlanLocation, LiveByTag, Exists, Mountpoint, and
// AvailableBytes, returning a derived context that answers those lookups from
// memory.
func WithInventory(ctx context.Context) context.Context {
	inv := &Inventory{
		byName:    map[string]invEntry{},
		byMount:   map[string]string{},
		liveByTag: map[string]string{},
	}
	out, err := run(ctx, "list", "-H", "-p", "-o", "name,mountpoint,canmount,mounted,available,"+Tag+","+PropKeptKind, "-t", "filesystem")
	if err != nil {
		return context.WithValue(ctx, invKey{}, inv)
	}
	type taggedCand struct {
		name string
		tag  string
	}
	var tagged []taggedCand
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 7 {
			continue
		}
		name := strings.TrimSpace(f[0])
		if name == "" {
			continue
		}
		mp := strings.TrimSpace(f[1])
		cm := strings.TrimSpace(f[2])
		if cm == "" {
			cm = "on"
		}
		mtd := strings.TrimSpace(f[3])
		if mtd == "" {
			mtd = "yes"
		}
		availStr := strings.TrimSpace(f[4])
		tag := strings.TrimSpace(f[5])
		keptKind := strings.TrimSpace(f[6])

		row := fsRow{
			name:       name,
			mountpoint: mp,
			canmount:   cm,
			mounted:    mtd,
		}
		inv.rows = append(inv.rows, row)
		inv.hasZFS = true
		if inv.firstPool == "" {
			pool, _, _ := strings.Cut(name, "/")
			inv.firstPool = pool
		}
		usable := usableMountpoint(row)
		entry := invEntry{mountpoint: usable}
		if usable != "" {
			if _, exists := inv.byMount[usable]; !exists {
				inv.byMount[usable] = name
			}
		}
		if n, perr := strconv.ParseInt(availStr, 10, 64); perr == nil {
			entry.available = n
			entry.hasAvail = true
		}
		inv.byName[name] = entry
		if tag != "" && tag != "-" && (keptKind == "-" || keptKind == "") {
			tagged = append(tagged, taggedCand{name: name, tag: tag})
		}
	}
	if len(tagged) > 0 {
		names := make([]string, len(tagged))
		for i, c := range tagged {
			names[i] = c.name
		}
		sources := localTagSources(ctx, names...)
		for _, c := range tagged {
			if sources != nil && !isLocalTagSource(sources[c.name]) {
				continue
			}
			if _, exists := inv.liveByTag[c.tag]; !exists {
				inv.liveByTag[c.tag] = c.name
			}
		}
	}
	return context.WithValue(ctx, invKey{}, inv)
}

func inventoryFromContext(ctx context.Context) *Inventory {
	if ctx == nil {
		return nil
	}
	inv, _ := ctx.Value(invKey{}).(*Inventory)
	return inv
}

func (inv *Inventory) availableBytes(name string) (int64, error) {
	if e, ok := inv.byName[name]; ok && e.hasAvail {
		return e.available, nil
	}
	return 0, fmt.Errorf("zfs get available %s: dataset not found", name)
}
