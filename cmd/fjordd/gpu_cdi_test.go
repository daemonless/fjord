package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/daemonless/fjord/pkg/doctor"
)

func TestSyncFreeBSDGPUCDIWriteIdempotentAndCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cdi", "fjord-gpu.json")
	info := doctor.GPUInfo{
		Available: true,
		Hardware:  true,
		Vendor:    "Intel",
		Devices: []string{
			"/dev/dri/renderD129",
			"/dev/dri/renderD128",
			"/dev/dri/card0",
			"/dev/drm/129",
			"/dev/drm/128",
			"/dev/dri/renderD128;evil",
			"/dev/drm/../passwd",
		},
		GIDs: []int{44},
	}

	if err := syncFreeBSDGPUCDI(path, info); err != nil {
		t.Fatalf("syncFreeBSDGPUCDI: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read CDI spec: %v", err)
	}
	var spec cdiSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse CDI spec: %v", err)
	}
	if spec.CDIVersion != "0.6.0" || spec.Kind != "fjord.daemonless.io/gpu" || len(spec.Devices) != 1 || spec.Devices[0].Name != "all" {
		t.Fatalf("unexpected CDI header: %+v", spec)
	}
	mounts := spec.Devices[0].ContainerEdits.Mounts
	if len(mounts) != 1 || mounts[0].Type != "devfs" || mounts[0].ContainerPath != "/dev" {
		t.Fatalf("unexpected CDI mounts: %+v", mounts)
	}
	wantOpts := []string{
		"ruleset=4",
		"rule=path dri unhide mode 0755",
		"rule=path dri/renderD128 unhide",
		"rule=path dri/renderD129 unhide",
		"rule=path drm unhide mode 0755",
		"rule=path drm/128 unhide mode 0660 group 44",
		"rule=path drm/129 unhide mode 0660 group 44",
	}
	if !slices.Equal(mounts[0].Options, wantOpts) {
		t.Fatalf("CDI devfs options =\n%v\nwant:\n%v", mounts[0].Options, wantOpts)
	}

	st1, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if err := syncFreeBSDGPUCDI(path, info); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	st2, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat2: %v", err)
	}
	if !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatalf("expected identical CDI spec not to be rewritten")
	}

	// Disappearing GPU removes stale CDI spec cleanly.
	if err := syncFreeBSDGPUCDI(path, doctor.GPUInfo{Available: false}); err != nil {
		t.Fatalf("cleanup sync: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected stale CDI spec removed, stat err = %v", err)
	}
}

func TestEnsureFreeBSDGPUCDISkipsLinuxAndNonPodman(t *testing.T) {
	origPath := freebsdGPUCDISpecPath
	t.Cleanup(func() { freebsdGPUCDISpecPath = origPath })
	freebsdGPUCDISpecPath = filepath.Join(t.TempDir(), "fjord-gpu.json")

	info := doctor.GPUInfo{
		Available: true,
		Devices:   []string{"/dev/dri/renderD128", "/dev/drm/128"},
		GIDs:      []int{44},
	}

	lx := &server{hostOSOverride: "linux", defEngine: "podman"}
	if err := lx.ensureFreeBSDGPUCDI(info, "podman"); err != nil {
		t.Fatalf("linux ensure: %v", err)
	}
	if _, err := os.Stat(freebsdGPUCDISpecPath); !os.IsNotExist(err) {
		t.Fatalf("expected Linux not to write FreeBSD CDI spec")
	}

	fb := &server{hostOSOverride: "freebsd", defEngine: "podman"}
	if err := fb.ensureFreeBSDGPUCDI(info, "appjail"); err != nil {
		t.Fatalf("appjail ensure: %v", err)
	}
	if _, err := os.Stat(freebsdGPUCDISpecPath); !os.IsNotExist(err) {
		t.Fatalf("expected AppJail not to write Podman CDI spec")
	}

	if err := fb.ensureFreeBSDGPUCDI(info, "podman"); err != nil {
		t.Fatalf("freebsd podman ensure: %v", err)
	}
	if _, err := os.Stat(freebsdGPUCDISpecPath); err != nil {
		t.Fatalf("expected FreeBSD Podman to write CDI spec: %v", err)
	}
}
