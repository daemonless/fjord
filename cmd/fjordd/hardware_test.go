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

func TestSetDirectorGPUCreatesOCIBlockAndCleansLegacyTopLevelEnv(t *testing.T) {
	// OCI service with container option but no initial oci: block.
	base := `services:
  app:
    name: app
    options:
      - container: 'args:--pull'
`
	on, err := setDirectorGPU(base, nil, true, []string{"/dev/dri/renderD128", "/dev/drm/128"}, []int{44}, nil)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	var parsed struct {
		Services map[string]struct {
			Environment []map[string]string `yaml:"environment"`
			OCI         struct {
				Environment []map[string]string `yaml:"environment"`
			} `yaml:"oci"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(on), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(parsed.Services["app"].Environment) != 0 {
		t.Fatalf("expected VIDEO_GID under oci.environment, got top-level %+v", parsed.Services["app"].Environment)
	}
	if len(parsed.Services["app"].OCI.Environment) != 1 || parsed.Services["app"].OCI.Environment[0]["VIDEO_GID"] != "44" {
		t.Fatalf("expected VIDEO_GID under oci.environment, got %+v", parsed.Services["app"].OCI.Environment)
	}

	// Disabling removes empty oci: mapping cleanly.
	off, err := setDirectorGPU(on, nil, false, []string{"/dev/dri/renderD128", "/dev/drm/128"}, []int{44}, nil)
	if err != nil {
		t.Fatalf("disable: %v", err)
	}
	if strings.Contains(off, "oci:") || strings.Contains(off, "VIDEO_GID") {
		t.Fatalf("expected empty oci block and VIDEO_GID removed:\n%s", off)
	}

	// Legacy top-level environment entry is also cleaned on disable.
	legacy := `services:
  app:
    name: app
    options:
      - container: 'args:--pull'
      - device: path dri unhide mode 0755
    environment:
      - VIDEO_GID: "44"
`
	cleaned, err := setDirectorGPU(legacy, nil, false, nil, []int{44}, nil)
	if err != nil {
		t.Fatalf("clean legacy: %v", err)
	}
	if strings.Contains(cleaned, "VIDEO_GID") || strings.Contains(cleaned, "path dri") {
		t.Fatalf("legacy GPU config not cleaned:\n%s", cleaned)
	}

	// OCI service declared with options[].from (without container: or oci:) also gets oci.environment.
	fromOnly := `services:
  app:
    name: app
    options:
      - from: 'ghcr.io/daemonless/jellyfin:latest'
`
	fromOn, err := setDirectorGPU(fromOnly, nil, true, []string{"/dev/dri/renderD128", "/dev/drm/128"}, []int{44}, nil)
	if err != nil {
		t.Fatalf("enable from-only OCI service: %v", err)
	}
	parsed = struct {
		Services map[string]struct {
			Environment []map[string]string `yaml:"environment"`
			OCI         struct {
				Environment []map[string]string `yaml:"environment"`
			} `yaml:"oci"`
		} `yaml:"services"`
	}{}
	if err := yaml.Unmarshal([]byte(fromOn), &parsed); err != nil {
		t.Fatalf("unmarshal from-only: %v", err)
	}
	if len(parsed.Services["app"].Environment) != 0 {
		t.Fatalf("from-only OCI service wrote top-level environment: %+v", parsed.Services["app"].Environment)
	}
	if len(parsed.Services["app"].OCI.Environment) != 1 || parsed.Services["app"].OCI.Environment[0]["VIDEO_GID"] != "44" {
		t.Fatalf("from-only OCI service missing oci.environment VIDEO_GID: %+v", parsed.Services["app"].OCI.Environment)
	}
}

func TestStackGPUNativeDirectorAndPersistentJailGuard(t *testing.T) {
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

	// Native AppJail stack (empty Compose, non-empty Director) succeeds atomically.
	native := &stack.Stack{
		Name: "native-gpu",
		Director: `services:
  app:
    name: app
    options:
      - container: 'args:--pull'
`,
	}
	if err := mgr.Save(native); err != nil {
		t.Fatalf("save native: %v", err)
	}
	if err := mgr.SaveState("native-gpu", &stack.State{GPU: &stack.GPUConfig{Mode: "optional"}}); err != nil {
		t.Fatalf("save state: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/stacks/native-gpu/gpu", bytes.NewReader([]byte(`{"enabled":true}`)))
	rr := httptest.NewRecorder()
	s.stackGPU(rr, req, "native-gpu")
	if rr.Code != http.StatusOK {
		t.Fatalf("native director gpu enable: status=%d body=%q", rr.Code, rr.Body.String())
	}
	reloaded, err := mgr.Get("native-gpu")
	if err != nil {
		t.Fatalf("reload native: %v", err)
	}
	if !strings.Contains(reloaded.Director, "path drm/128 unhide mode 0660 group 44") || !strings.Contains(reloaded.Director, "VIDEO_GID") {
		t.Fatalf("native director not updated:\n%s", reloaded.Director)
	}
	if reloaded.State == nil || !reloaded.State.GPUEnabled {
		t.Fatalf("native state not persisted: %+v", reloaded.State)
	}
	if pending := s.pendingFor(reloaded); len(pending) != 1 || pending[0] != "app" {
		t.Fatalf("native director pending services = %v, want [app]", pending)
	}

	// Persistent jail rejects GPU toggle with 400.
	pj := &stack.Stack{Name: "devbox", Compose: "services:\n  devbox:\n    image: alpine\n"}
	if err := mgr.Save(pj); err != nil {
		t.Fatalf("save pj: %v", err)
	}
	if err := mgr.SaveState("devbox", &stack.State{PersistentJail: true}); err != nil {
		t.Fatalf("save pj state: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/api/stacks/devbox/gpu", bytes.NewReader([]byte(`{"enabled":true}`)))
	rr2 := httptest.NewRecorder()
	s.stackGPU(rr2, req2, "devbox")
	if rr2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on persistent jail gpu toggle, got %d body=%q", rr2.Code, rr2.Body.String())
	}
}
