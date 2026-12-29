package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/catalog"
	composepkg "github.com/daemonless/fjord/pkg/compose"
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
			Devices:   []string{"/dev/dri/renderD128"},
			GIDs:      []int{992},
		}
	}

	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	s := &server{manager: mgr, fjordRoot: root, hostOSOverride: "linux", defEngine: "podman"}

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
	if !strings.Contains(reloaded.Compose, "/dev/dri/renderD128:/dev/dri/renderD128") {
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
	if strings.Contains(reloaded.Compose, "/dev/dri/renderD128") {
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
	s := &server{manager: mgr, fjordRoot: root, hostOSOverride: "linux", defEngine: "podman"}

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

func TestGPUEngineGatingFreeBSDvsLinux(t *testing.T) {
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

	cfg := &stack.GPUConfig{Mode: "optional", Vendors: []string{"intel"}}
	info := detectGPUFn()

	// FreeBSD + Podman: supported via CDI (/var/run/cdi/fjord-gpu.json).
	origCDI := freebsdGPUCDISpecPath
	t.Cleanup(func() { freebsdGPUCDISpecPath = origCDI })
	freebsdGPUCDISpecPath = filepath.Join(t.TempDir(), "fjord-gpu.json")

	fb := &server{hostOSOverride: "freebsd", defEngine: "podman"}
	if ok, reason := fb.gpuSupportedForEngine("podman"); !ok || reason != "" {
		t.Fatalf("FreeBSD podman gpuSupportedForEngine = (%v, %q), want (true, \"\")", ok, reason)
	}
	pFBPodman := fb.buildGPUPlan(cfg, true, info, "podman")
	if !pFBPodman.Available || pFBPodman.Mismatch != "" {
		t.Fatalf("FreeBSD podman buildGPUPlan = %+v, want available", pFBPodman)
	}

	// FreeBSD + AppJail: supported.
	if ok, reason := fb.gpuSupportedForEngine("appjail"); !ok || reason != "" {
		t.Fatalf("FreeBSD appjail gpuSupportedForEngine = (%v, %q), want (true, \"\")", ok, reason)
	}
	pFBAppJail := fb.buildGPUPlan(cfg, true, info, "appjail")
	if !pFBAppJail.Available || pFBAppJail.Mismatch != "" {
		t.Fatalf("FreeBSD appjail buildGPUPlan = %+v, want available", pFBAppJail)
	}

	// Linux + Podman: supported.
	lx := &server{hostOSOverride: "linux", defEngine: "podman"}
	if ok, reason := lx.gpuSupportedForEngine("podman"); !ok || reason != "" {
		t.Fatalf("Linux podman gpuSupportedForEngine = (%v, %q), want (true, \"\")", ok, reason)
	}
	pLxPodman := lx.buildGPUPlan(cfg, true, info, "podman")
	if !pLxPodman.Available || pLxPodman.Mismatch != "" {
		t.Fatalf("Linux podman buildGPUPlan = %+v, want available", pLxPodman)
	}

	// Day-2 stackGPU on FreeBSD Podman rejects enable (409) but allows disabling
	// an already-enabled GPU config cleanly (200).
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	fb.manager = mgr
	fb.fjordRoot = root

	st := &stack.Stack{
		Name: "jellyfin",
		Compose: `services:
  jellyfin:
    image: ghcr.io/daemonless/jellyfin:latest
    devices:
      - /dev/drm/128:/dev/drm/128
    group_add:
      - "44"
    environment:
      VIDEO_GID: "44"
`,
	}
	if err := mgr.Save(st); err != nil {
		t.Fatalf("save stack: %v", err)
	}
	if err := mgr.SaveState("jellyfin", &stack.State{
		Engine:     "podman",
		GPU:        cfg,
		GPUEnabled: true,
	}); err != nil {
		t.Fatalf("save state: %v", err)
	}

	// Enabling on FreeBSD Podman writes the CDI spec and updates compose.yaml
	// to fjord.daemonless.io/gpu=all (replacing legacy /dev/drm/128).
	enReq := httptest.NewRequest(http.MethodPost, "/api/stacks/jellyfin/gpu", bytes.NewReader([]byte(`{"enabled":true}`)))
	enRR := httptest.NewRecorder()
	fb.stackGPU(enRR, enReq, "jellyfin")
	if enRR.Code != http.StatusOK {
		t.Fatalf("FreeBSD podman enable = (%d, %q), want 200", enRR.Code, enRR.Body.String())
	}
	if _, err := os.Stat(freebsdGPUCDISpecPath); err != nil {
		t.Fatalf("expected CDI spec written on FreeBSD podman enable: %v", err)
	}
	enabledSt, err := mgr.Get("jellyfin")
	if err != nil {
		t.Fatalf("reload after enable: %v", err)
	}
	if !strings.Contains(enabledSt.Compose, composepkg.FreeBSDGPUCDIDevice) || strings.Contains(enabledSt.Compose, "/dev/drm/128") {
		t.Fatalf("expected CDI device in compose and legacy /dev/drm/128 replaced:\n%s", enabledSt.Compose)
	}

	// Disabling an already-enabled FreeBSD Podman stack succeeds cleanly.
	disReq := httptest.NewRequest(http.MethodPost, "/api/stacks/jellyfin/gpu", bytes.NewReader([]byte(`{"enabled":false}`)))
	disRR := httptest.NewRecorder()
	fb.stackGPU(disRR, disReq, "jellyfin")
	if disRR.Code != http.StatusOK {
		t.Fatalf("FreeBSD podman disable = (%d, %q), want 200", disRR.Code, disRR.Body.String())
	}
	reloaded, err := mgr.Get("jellyfin")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if strings.Contains(reloaded.Compose, composepkg.FreeBSDGPUCDIDevice) || strings.Contains(reloaded.Compose, "/dev/drm/128") || strings.Contains(reloaded.Compose, "VIDEO_GID") {
		t.Fatalf("expected GPU removed from compose after FreeBSD podman disable:\n%s", reloaded.Compose)
	}
}

func TestStackGPUViewBackfillAndDiskTruth(t *testing.T) {
	origDetect := detectGPUFn
	t.Cleanup(func() { detectGPUFn = origDetect })
	detectGPUFn = func() doctor.GPUInfo {
		return doctor.GPUInfo{
			Available: true,
			Hardware:  true,
			Vendor:    "Intel",
			Devices:   []string{"/dev/dri/renderD128"},
			GIDs:      []int{992},
		}
	}

	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))

	// Seed a catalog manifest for jellyfin declaring optional GPU support.
	catDir := filepath.Join(root, "catalog")
	srcDir := filepath.Join(catDir, "default")
	if err := os.MkdirAll(filepath.Join(srcDir, "manifests"), 0o755); err != nil {
		t.Fatal(err)
	}
	rawCat, _ := json.Marshal(map[string]any{
		"apps": []map[string]any{{"id": "jellyfin", "name": "Jellyfin"}},
	})
	if err := os.WriteFile(filepath.Join(srcDir, "catalog.json"), rawCat, 0o644); err != nil {
		t.Fatal(err)
	}
	const jfManifest = `name: jellyfin
services:
  jellyfin:
    image: ghcr.io/example/jellyfin:latest
x-fjord:
  hardware:
    gpu:
      mode: optional
      vendors:
        - intel
      api:
        - vaapi
`
	if err := os.WriteFile(filepath.Join(srcDir, "manifests", "jellyfin.yaml"), []byte(jfManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	cat := catalog.New(catDir, []catalog.Source{{ID: "default", Name: "default", URL: "http://example.invalid/cat"}})

	s := &server{
		manager:        mgr,
		cat:            cat,
		fjordRoot:      root,
		hostOSOverride: "linux",
		defEngine:      "podman",
	}

	// (a) v0.5.1 catalog stack with State.GPU == nil exposes stackGPUView without mutating state.json.
	v051 := &stack.Stack{
		Name: "jellyfin",
		Compose: `services:
  jellyfin:
    image: ghcr.io/example/jellyfin:latest
`,
	}
	if err := mgr.Save(v051); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("jellyfin", &stack.State{
		Engine: "podman",
		Origin: stack.OriginInfo{Type: "catalog", AppID: "jellyfin", Catalog: "default"},
	}); err != nil {
		t.Fatal(err)
	}
	loaded, err := mgr.Get("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	view := s.stackGPUView(context.Background(), loaded)
	if view == nil || view.Mode != "optional" || !view.Available || view.Enabled {
		t.Fatalf("v0.5.1 backfill stackGPUView = %+v, want optional/available/disabled", view)
	}
	// Reading stackGPUView must not mutate state.json on disk.
	afterRead, _ := mgr.LoadState("jellyfin")
	if afterRead.GPU != nil {
		t.Fatalf("stackGPUView mutated state.json on read: %+v", afterRead.GPU)
	}

	// Toggling GPU caches State.GPU on disk.
	req := httptest.NewRequest(http.MethodPost, "/api/stacks/jellyfin/gpu", bytes.NewReader([]byte(`{"enabled":true}`)))
	rr := httptest.NewRecorder()
	s.stackGPU(rr, req, "jellyfin")
	if rr.Code != http.StatusOK {
		t.Fatalf("enable GPU on v0.5.1 stack = (%d, %q)", rr.Code, rr.Body.String())
	}
	afterToggle, _ := mgr.LoadState("jellyfin")
	if afterToggle.GPU == nil || len(afterToggle.GPU.Vendors) != 1 || afterToggle.GPU.Vendors[0] != "intel" {
		t.Fatalf("expected State.GPU cached on toggle, got %+v", afterToggle.GPU)
	}

	// (b) Manually removing /dev/dri from compose.yaml updates stackGPUView.Enabled to false
	// even though state.json still has stale GPUEnabled=true.
	edited, err := mgr.Get("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	if viewOn := s.stackGPUView(context.Background(), edited); viewOn == nil || !viewOn.Enabled {
		t.Fatalf("expected Enabled=true when /dev/dri is present, got %+v", viewOn)
	}
	edited.Compose = `services:
  jellyfin:
    image: ghcr.io/example/jellyfin:latest
`
	if err := mgr.Save(edited); err != nil {
		t.Fatal(err)
	}
	reloaded, err := mgr.Get("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.State.GPUEnabled {
		t.Fatalf("precondition failed: expected stale state.json GPUEnabled=true")
	}
	viewOff := s.stackGPUView(context.Background(), reloaded)
	if viewOff == nil || viewOff.Enabled {
		t.Fatalf("expected Enabled=false after manual /dev/dri removal, got %+v", viewOff)
	}

	// Director-backed stack derives Enabled from appjail-director.yml on disk.
	aj := &stack.Stack{
		Name: "aj-jf",
		Director: `services:
  jellyfin:
    name: jellyfin
    options:
      - device: path dri unhide mode 0755
`,
		State: &stack.State{
			Engine:     "appjail",
			GPU:        &stack.GPUConfig{Mode: "optional"},
			GPUEnabled: false, // stale false on disk
		},
	}
	fb := &server{hostOSOverride: "freebsd", defEngine: "appjail"}
	if v := fb.stackGPUView(context.Background(), aj); v == nil || !v.Enabled {
		t.Fatalf("expected AppJail director GPU Enabled=true from disk, got %+v", v)
	}
	aj.Director = "services:\n  jellyfin:\n    name: jellyfin\n"
	aj.State.GPUEnabled = true // stale true on disk
	if v := fb.stackGPUView(context.Background(), aj); v == nil || v.Enabled {
		t.Fatalf("expected AppJail director GPU Enabled=false after rule removal, got %+v", v)
	}
}

func TestStackDismissGPUHint(t *testing.T) {
	origDetect := detectGPUFn
	t.Cleanup(func() { detectGPUFn = origDetect })
	detectGPUFn = func() doctor.GPUInfo {
		return doctor.GPUInfo{
			Available: true,
			Hardware:  true,
			Vendor:    "AMD",
			Devices:   []string{"/dev/dri/renderD128"},
			GIDs:      []int{44},
		}
	}

	root := t.TempDir()
	mgr := stack.NewManager(root)
	st := &stack.Stack{
		Name: "jellyfin",
		Compose: `services:
  jellyfin:
    image: ghcr.io/example/jellyfin:latest
    devices:
      - /dev/dri/renderD128:/dev/dri/renderD128
`,
	}
	if err := mgr.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("jellyfin", &stack.State{
		SchemaVersion: 1,
		DesiredState:  "running",
		GPUEnabled:    true,
		GPU: &stack.GPUConfig{
			Mode: "optional",
			Hint: "Enable VA-API in Jellyfin under Dashboard -> Playback -> Transcoding (/dev/dri/renderD128).",
		},
	}); err != nil {
		t.Fatal(err)
	}

	s := &server{manager: mgr, hostOSOverride: "linux", defEngine: "podman"}

	// Existing stacks without pending_hints (upgraded from older fjord) are not nagged.
	loaded, err := mgr.Get("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	view := s.stackGPUView(context.Background(), loaded)
	if view == nil || !view.Enabled || view.HintPending {
		t.Fatalf("existing stack stackGPUView = %+v, want enabled with HintPending=false", view)
	}

	// Mark pending (as a fresh GPU install does): HintPending becomes true.
	if err := mgr.UpdateState("jellyfin", func(cur *stack.State) *stack.State {
		cur.AddPendingHint(stack.HintGPU)
		return cur
	}); err != nil {
		t.Fatal(err)
	}
	loaded, err = mgr.Get("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	view = s.stackGPUView(context.Background(), loaded)
	if view == nil || !view.Enabled || !view.HintPending {
		t.Fatalf("pending stackGPUView = %+v, want enabled with HintPending=true", view)
	}

	// Reject unknown hint ID.
	badRR := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodPost, "/api/stacks/jellyfin/hints/dismiss", strings.NewReader(`{"id":"nope"}`))
	s.handleStackRoutes(badRR, badReq)
	if badRR.Code != http.StatusBadRequest {
		t.Fatalf("invalid hint id status = %d, want 400", badRR.Code)
	}

	// Reject unknown stack.
	missRR := httptest.NewRecorder()
	missReq := httptest.NewRequest(http.MethodPost, "/api/stacks/missing/hints/dismiss", strings.NewReader(`{"id":"gpu"}`))
	s.handleStackRoutes(missRR, missReq)
	if missRR.Code != http.StatusNotFound {
		t.Fatalf("missing stack status = %d, want 404", missRR.Code)
	}

	// Dismissing "gpu" clears pending_hints in state.json and flips HintPending=false.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/stacks/jellyfin/hints/dismiss", strings.NewReader(`{"id":"gpu"}`))
	s.handleStackRoutes(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("dismiss hint status = %d body=%q, want 204", rr.Code, rr.Body.String())
	}
	afterDismiss, err := mgr.Get("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	view = s.stackGPUView(context.Background(), afterDismiss)
	if view == nil || view.HintPending {
		t.Fatalf("after dismiss stackGPUView = %+v, want HintPending=false", view)
	}

	// Toggling GPU off clears pending, and toggling back on sets HintPending=true again.
	offRR := httptest.NewRecorder()
	offReq := httptest.NewRequest(http.MethodPost, "/api/stacks/jellyfin/gpu", strings.NewReader(`{"enabled":false}`))
	s.stackGPU(offRR, offReq, "jellyfin")
	if offRR.Code != http.StatusOK {
		t.Fatalf("disable GPU status = %d body=%q, want 200", offRR.Code, offRR.Body.String())
	}
	onRR := httptest.NewRecorder()
	onReq := httptest.NewRequest(http.MethodPost, "/api/stacks/jellyfin/gpu", strings.NewReader(`{"enabled":true}`))
	s.stackGPU(onRR, onReq, "jellyfin")
	if onRR.Code != http.StatusOK {
		t.Fatalf("enable GPU status = %d body=%q, want 200", onRR.Code, onRR.Body.String())
	}
	afterReenable, err := mgr.Get("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	view = s.stackGPUView(context.Background(), afterReenable)
	if view == nil || !view.Enabled || !view.HintPending {
		t.Fatalf("after re-enable stackGPUView = %+v, want Enabled=true HintPending=true", view)
	}
}
