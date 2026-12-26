package doctor

import (
	"context"
	"fmt"
	"strings"
)

// GPUInfo describes render-node GPU availability on this host.
// Only render nodes (/dev/dri/renderD* and backing /dev/drm/<N> on FreeBSD)
// are collected; display/modesetting card* nodes are never exposed.
type GPUInfo struct {
	Available bool     `json:"available"`
	Hardware  bool     `json:"hardware"`
	Vendor    string   `json:"vendor,omitempty"`
	Devices   []string `json:"devices,omitempty"`
	GIDs      []int    `json:"gids,omitempty"`
}

// DetectGPU probes the host for DRM render nodes and GPU PCI hardware.
// Replaced in tests via detectGPUFn.
var detectGPUFn = detectGPUPlatform

// DetectGPU returns host GPU render-node availability and metadata.
func DetectGPU() GPUInfo {
	return detectGPUFn()
}

func gpuCheck() Check {
	return Check{
		ID:       "gpu-dri",
		Name:     "host GPU (/dev/dri)",
		Group:    "extras",
		HostOnly: true,
		Optional: true,
		Probe:    gpuProbe,
		Why:      "Optional GPU acceleration uses DRM render nodes only (/dev/dri/renderD* and backing /dev/drm/<N> on FreeBSD). fjord never auto-installs kernel graphics drivers.",
	}
}

func gpuProbe(_ context.Context) (Status, string) {
	info := DetectGPU()
	if info.Available {
		label := "GPU ready"
		if info.Vendor != "" {
			label = info.Vendor + " GPU ready"
		}
		if len(info.Devices) > 0 {
			return OK, fmt.Sprintf("%s (%s)", label, strings.Join(info.Devices, ", "))
		}
		return OK, label
	}
	if info.Hardware {
		return Unknown, gpuDriverHint()
	}
	return OK, "no GPU detected on this host"
}

func vendorNameFromHex(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0x8086":
		return "Intel"
	case "0x1002":
		return "AMD"
	case "0x10de":
		return "NVIDIA"
	default:
		return ""
	}
}

func appendUniqueInt(list []int, v int) []int {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

func appendUniqueStr(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}
