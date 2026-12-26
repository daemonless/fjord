package main

import (
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestSetDirectorGPURoundTrip(t *testing.T) {
	base := `options:
  overwrite: force
services:
  jellyfin:
    name: jellyfin
    options:
      - virtualnet: ':lan default'
`
	on, err := setDirectorGPU(
		base,
		nil,
		true,
		[]string{"/dev/dri/renderD128", "/dev/drm/128", "/dev/dri/card0"},
		[]int{44},
		map[string]string{"JELLYFIN_HWACCEL": "vaapi"},
	)
	if err != nil {
		t.Fatalf("enable director GPU: %v", err)
	}
	for _, want := range []string{
		"path dri unhide mode 0755",
		"path dri/renderD* unhide",
		"path drm unhide mode 0755",
		"path drm/128 unhide mode 0660 group 44",
		"VIDEO_GID: \"44\"",
		"JELLYFIN_HWACCEL: vaapi",
	} {
		if !strings.Contains(on, want) {
			t.Errorf("enabled director missing %q:\n%s", want, on)
		}
	}
	if strings.Contains(on, "card0") {
		t.Errorf("must never expose card0:\n%s", on)
	}

	off, err := setDirectorGPU(
		on,
		nil,
		false,
		[]string{"/dev/dri/renderD128", "/dev/drm/128"},
		[]int{44},
		map[string]string{"JELLYFIN_HWACCEL": "vaapi"},
	)
	if err != nil {
		t.Fatalf("disable director GPU: %v", err)
	}
	for _, gone := range []string{"path dri", "path drm", "VIDEO_GID", "JELLYFIN_HWACCEL"} {
		if strings.Contains(off, gone) {
			t.Errorf("disabled director still contains %q:\n%s", gone, off)
		}
	}
	if !strings.Contains(off, "virtualnet") {
		t.Errorf("disabled director dropped unrelated option:\n%s", off)
	}
}

func TestGPUVendorMatches(t *testing.T) {
	cfg := &stack.GPUConfig{Mode: "optional", Vendors: []string{"intel"}}
	intel := doctor.GPUInfo{Available: true, Vendor: "Intel", Devices: []string{"/dev/dri/renderD128"}}
	amd := doctor.GPUInfo{Available: true, Vendor: "AMD", Devices: []string{"/dev/dri/renderD128"}}

	pIntel := buildGPUPlan(cfg, true, intel)
	if !pIntel.Available || !pIntel.Enabled || pIntel.Mismatch != "" {
		t.Fatalf("expected Intel GPU to match: %+v", pIntel)
	}
	pAMD := buildGPUPlan(cfg, false, amd)
	if pAMD.Available || pAMD.Enabled || !strings.Contains(pAMD.Mismatch, "intel") {
		t.Fatalf("expected AMD GPU to mismatch intel-only app: %+v", pAMD)
	}
	// Previously enabled stack keeps Enabled=true so Day-2 can still turn it off.
	pAMDEnabled := buildGPUPlan(cfg, true, amd)
	if pAMDEnabled.Available || !pAMDEnabled.Enabled || !strings.Contains(pAMDEnabled.Mismatch, "intel") {
		t.Fatalf("expected previously enabled mismatched stack to stay toggleable: %+v", pAMDEnabled)
	}
}
