//go:build !freebsd && !linux

package doctor

func detectGPUPlatform() GPUInfo { return GPUInfo{} }

func gpuDriverHint() string {
	return "GPU hardware detected, but /dev/dri/renderD* is missing"
}
