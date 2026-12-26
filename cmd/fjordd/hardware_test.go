package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/stack"
	"gopkg.in/yaml.v3"
)

func TestSetDirectorGPURoundTrip(t *testing.T) {
	base := `options:
  overwrite: force
services:
  jellyfin:
    name: jellyfin
    options:
      - virtualnet: ':lan default'
    oci:
      user: root
      environment:
        - PUID: '1000'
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

	// Verify OCI services place GPU env under services.<svc>.oci.environment, not top-level environment.
	var parsed struct {
		Services map[string]struct {
			Environment []map[string]string `yaml:"environment"`
			OCI         struct {
				Environment []map[string]string `yaml:"environment"`
			} `yaml:"oci"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(on), &parsed); err != nil {
		t.Fatalf("parse enabled director yaml: %v", err)
	}
	svc := parsed.Services["jellyfin"]
	if len(svc.Environment) != 0 {
		t.Fatalf("OCI service wrote GPU env to top-level environment instead of oci.environment: %+v", svc.Environment)
	}
	gotOCIEnv := map[string]string{}
	for _, entry := range svc.OCI.Environment {
		for k, v := range entry {
			gotOCIEnv[k] = v
		}
	}
	if gotOCIEnv["VIDEO_GID"] != "44" || gotOCIEnv["JELLYFIN_HWACCEL"] != "vaapi" || gotOCIEnv["PUID"] != "1000" {
		t.Fatalf("unexpected oci.environment: %+v", gotOCIEnv)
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
	for _, keep := range []string{"virtualnet", "PUID"} {
		if !strings.Contains(off, keep) {
			t.Errorf("disabled director dropped unrelated entry %q:\n%s", keep, off)
		}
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

func TestStackGPUPersistsStateAndCompose(t *testing.T) {
	origDetect := detectGPUFn
	t.Cleanup(func() { detectGPUFn = origDetect })
	detectGPUFn = func() doctor.GPUInfo {
		return doctor.GPUInfo{
			Available: true,
			Hardware:  true,
			Vendor:    "Intel",
			Devices:   []string{"/dev/dri/renderD128", "/dev/drm/128"},
			GIDs:      []int{44},
		}
	}

	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	s := &server{manager: mgr, fjordRoot: root}

	st := &stack.Stack{
		Name: "birdnet",
		Compose: `services:
  birdnet-go:
    image: ghcr.io/daemonless/birdnet-go:latest
`,
	}
	if err := mgr.Save(st); err != nil {
		t.Fatalf("save stack: %v", err)
	}
	if err := mgr.SaveState("birdnet", &stack.State{
		GPU: &stack.GPUConfig{
			Mode:    "optional",
			Vendors: []string{"intel"},
		},
		GPUEnabled: false,
	}); err != nil {
		t.Fatalf("save state: %v", err)
	}

	postToggle := func(enabled bool) gpuPlan {
		t.Helper()
		body, _ := json.Marshal(map[string]bool{"enabled": enabled})
		req := httptest.NewRequest(http.MethodPost, "/api/stacks/birdnet/gpu", bytes.NewReader(body))
		rr := httptest.NewRecorder()
		s.stackGPU(rr, req, "birdnet")
		if rr.Code != http.StatusOK {
			t.Fatalf("POST gpu enabled=%v: status=%d body=%q", enabled, rr.Code, rr.Body.String())
		}
		var plan gpuPlan
		if err := json.Unmarshal(rr.Body.Bytes(), &plan); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return plan
	}

	// Enable GPU and verify state.json + compose.yaml both persisted on disk.
	onPlan := postToggle(true)
	if !onPlan.Enabled || !onPlan.Available {
		t.Fatalf("expected enabled GPU plan, got %+v", onPlan)
	}
	reloaded, err := mgr.Get("birdnet")
	if err != nil {
		t.Fatalf("reload after enable: %v", err)
	}
	if reloaded.State == nil || !reloaded.State.GPUEnabled {
		t.Fatalf("state.json did not persist GPUEnabled=true: %+v", reloaded.State)
	}
	if !strings.Contains(reloaded.Compose, "/dev/drm/128:/dev/drm/128") {
		t.Fatalf("compose.yaml missing GPU device after enable:\n%s", reloaded.Compose)
	}

	// Disable GPU and verify state.json + compose.yaml both updated on disk.
	offPlan := postToggle(false)
	if offPlan.Enabled {
		t.Fatalf("expected disabled GPU plan, got %+v", offPlan)
	}
	reloaded, err = mgr.Get("birdnet")
	if err != nil {
		t.Fatalf("reload after disable: %v", err)
	}
	if reloaded.State == nil || reloaded.State.GPUEnabled {
		t.Fatalf("state.json did not persist GPUEnabled=false: %+v", reloaded.State)
	}
	if strings.Contains(reloaded.Compose, "/dev/drm/128") {
		t.Fatalf("compose.yaml still has GPU device after disable:\n%s", reloaded.Compose)
	}
	if _, err := os.Stat(filepath.Join(root, "stacks", "birdnet", "state.json")); err != nil {
		t.Fatalf("expected state.json on disk: %v", err)
	}
}
