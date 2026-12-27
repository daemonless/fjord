//go:build linux

package doctor

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

func detectGPUPlatform() GPUInfo {
	var info GPUInfo
	matches, _ := filepath.Glob("/dev/dri/renderD*")
	sort.Strings(matches)
	for _, p := range matches {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		info.Devices = appendUniqueStr(info.Devices, p)
		if stat, ok := st.Sys().(*syscall.Stat_t); ok {
			info.GIDs = appendUniqueInt(info.GIDs, int(stat.Gid))
		}
		if info.Vendor == "" {
			base := filepath.Base(p)
			if b, err := os.ReadFile(filepath.Join("/sys/class/drm", base, "device/vendor")); err == nil {
				info.Vendor = vendorNameFromHex(string(b))
			}
		}
	}
	if len(info.Devices) > 0 {
		info.Available = true
		info.Hardware = true
		return info
	}
	classes, _ := filepath.Glob("/sys/bus/pci/devices/*/class")
	for _, c := range classes {
		if b, err := os.ReadFile(c); err == nil && strings.HasPrefix(strings.TrimSpace(string(b)), "0x03") {
			if v, err := os.ReadFile(filepath.Join(filepath.Dir(c), "vendor")); err == nil {
				if vendor := vendorNameFromHex(string(v)); vendor != "" {
					info.Hardware = true
					info.Vendor = vendor
					break
				}
			}
		}
	}
	return info
}

func gpuDriverHint() string {
	return "GPU hardware detected, but /dev/dri/renderD* is missing (check kernel DRM driver on the host)"
}
