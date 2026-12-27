package appjail

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// HostMounts implements engine.MountLister, returning every absolute host path
// referenced in any AppJail jail's fstab so leftover data deletion never
// removes directories mounted by unmanaged or running jails.
func (b *Backend) HostMounts(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, "appjail", "jail", "list", "-HIpt", "name").Output()
	if err != nil {
		return nil, fmt.Errorf("appjail jail list: %w", err)
	}
	var mounts []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		fout, err := exec.CommandContext(ctx, "appjail", "fstab", "jail", name, "list", "-HIpt", "device").Output()
		if err != nil {
			return nil, fmt.Errorf("appjail fstab %s: %w", name, err)
		}
		for _, fline := range strings.Split(strings.TrimSpace(string(fout)), "\n") {
			dev := strings.TrimSpace(fline)
			if filepath.IsAbs(dev) {
				mounts = append(mounts, filepath.Clean(dev))
			}
		}
	}
	return mounts, nil
}
