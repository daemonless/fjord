//go:build freebsd

package doctor

import (
	"os"
	"os/exec"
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
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		st, err := os.Stat(real)
		if err != nil || st.IsDir() {
			continue
		}
		info.Devices = appendUniqueStr(info.Devices, p)
		// FreeBSD /dev/dri/renderD128 is a symlink to ../drm/128; expose the
		// backing /dev/drm/<N> node too or the symlink dangles in the jail.
		if strings.HasPrefix(real, "/dev/drm/") {
			info.Devices = appendUniqueStr(info.Devices, real)
		}
		if stat, ok := st.Sys().(*syscall.Stat_t); ok {
			info.GIDs = appendUniqueInt(info.GIDs, int(stat.Gid))
		}
	}
	if len(info.Devices) > 0 {
		info.Available = true
		info.Hardware = true
		info.Vendor = detectFreeBSDGPUVendor()
		return info
	}
	out, err := exec.Command("pciconf", "-lv").Output()
	if err == nil && hasFreeBSDDisplayPCI(string(out)) {
		info.Hardware = true
		info.Vendor = vendorFromPCIConf(string(out))
	}
	return info
}

func hasFreeBSDDisplayPCI(out string) bool {
	return strings.Contains(out, "class=0x03")
}

func detectFreeBSDGPUVendor() string {
	out, err := exec.Command("pciconf", "-lv").Output()
	if err != nil {
		return ""
	}
	return vendorFromPCIConf(string(out))
}

func vendorFromPCIConf(out string) string {
	var blocks []string
	var cur strings.Builder
	for _, line := range strings.Split(out, "\n") {
		if line != "" && line[0] != ' ' && line[0] != '\t' {
			if cur.Len() > 0 {
				blocks = append(blocks, cur.String())
				cur.Reset()
			}
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
	}
	if cur.Len() > 0 {
		blocks = append(blocks, cur.String())
	}
	for _, b := range blocks {
		if !strings.Contains(b, "class=0x03") {
			continue
		}
		lines := strings.Split(b, "\n")
		// Prefer the class=0x03 PCI header line's vendor=0xXXXX hex ID.
		if idx := strings.Index(lines[0], "vendor=0x"); idx >= 0 {
			hex := lines[0][idx+7:]
			if end := strings.IndexAny(hex, " \t"); end > 0 {
				hex = hex[:end]
			}
			if name := vendorNameFromHex(hex); name != "" {
				return name
			}
		}
		for _, line := range lines[1:] {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "vendor") {
				if idx := strings.Index(line, "'"); idx >= 0 {
					v := strings.ToLower(strings.Trim(line[idx:], "'"))
					switch {
					case strings.Contains(v, "nvidia"):
						return "NVIDIA"
					case strings.Contains(v, "intel"):
						return "Intel"
					case strings.Contains(v, "amd"), strings.Contains(v, "advanced micro devices"):
						return "AMD"
					}
				}
			}
		}
	}
	return ""
}

func gpuDriverHint() string {
	return "GPU hardware detected, but /dev/dri/renderD* is missing (install drm-kmod and load i915kms or amdgpu on the host)"
}
