package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/catalog"
	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestSupportedPlatformsFor(t *testing.T) {
	podmanFreeBSD := engine.Capabilities{LinuxCompat: true}
	appjailFreeBSD := engine.Capabilities{LinuxCompat: false, DirectorBundles: true}

	if got := engine.SupportedPlatformsFor("freebsd", "amd64", podmanFreeBSD, false); !slices.Equal(got, []string{"freebsd/amd64"}) {
		t.Errorf("podman allowLinux=false: %v", got)
	}
	if got := engine.SupportedPlatformsFor("freebsd", "amd64", podmanFreeBSD, true); !slices.Equal(got, []string{"freebsd/amd64", "linux/amd64"}) {
		t.Errorf("podman allowLinux=true: %v", got)
	}
	if got := engine.SupportedPlatformsFor("freebsd", "arm64", podmanFreeBSD, true); !slices.Equal(got, []string{"freebsd/arm64", "linux/arm64"}) {
		t.Errorf("podman arm64 allowLinux=true: %v", got)
	}
	if got := engine.SupportedPlatformsFor("freebsd", "amd64", appjailFreeBSD, true); !slices.Equal(got, []string{"freebsd/amd64"}) {
		t.Errorf("appjail allowLinux=true: %v", got)
	}
	if got := engine.SupportedPlatformsFor("linux", "amd64", engine.Capabilities{}, true); !slices.Equal(got, []string{"linux/amd64"}) {
		t.Errorf("linux podman: %v", got)
	}
}

func TestLinuxContainersSettingsAndDirectory(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))

	dirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[
			{"id":"daemonless","name":"daemonless","url":"https://catalog.example/v1/daemonless","os":["freebsd"],"engines":["podman","appjail"]},
			{"id":"bases-linux","name":"Linux Bases","kind":"bases","url":"https://catalog.example/v1/bases-linux","os":["linux"],"linuxCompat":true,"engines":["podman","appjail"]},
			{"id":"linuxserver","name":"linuxserver","url":"https://catalog.example/v1/linuxserver","os":["linux"],"engines":["podman"]}
		]`))
	}))
	defer dirSrv.Close()

	// Linux host: unsupported and refused on PUT.
	lx := &server{
		fjordRoot:      root,
		manager:        mgr,
		backends:       map[string]engine.Backend{"podman": &planTestBackend{caps: engine.Capabilities{}}},
		defEngine:      "podman",
		hostOSOverride: "linux",
	}
	rec := httptest.NewRecorder()
	lx.handleLinuxContainersSettings(rec, httptest.NewRequest(http.MethodGet, "/api/settings/linux-containers", nil))
	var lxResp linuxContainersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &lxResp); err != nil {
		t.Fatal(err)
	}
	if lxResp.Supported || lxResp.Enabled {
		t.Fatalf("linux host resp = %+v, want supported=false, enabled=false", lxResp)
	}
	recPut := httptest.NewRecorder()
	lx.handleLinuxContainersSettings(recPut, httptest.NewRequest(http.MethodPut, "/api/settings/linux-containers", strings.NewReader(`{"enabled":true}`)))
	if recPut.Code != http.StatusConflict {
		t.Fatalf("linux enable status = %d, want 409", recPut.Code)
	}

	// FreeBSD host with Podman: off by default, toggles cleanly, updates catalog + directory.
	linuxStatus := doctor.Warn
	srv := &server{
		fjordRoot:      root,
		manager:        mgr,
		backends:       map[string]engine.Backend{"podman": &planTestBackend{caps: engine.Capabilities{LinuxCompat: true}}},
		defEngine:      "podman",
		hostOSOverride: "freebsd",
		checkOneFn: func(_ context.Context, _ doctor.Config, id string) (doctor.Result, bool) {
			if id != "linuxulator" {
				return doctor.Result{}, false
			}
			return doctor.Result{
				ID:          "linuxulator",
				Name:        "Linuxulator",
				Status:      linuxStatus,
				Detail:      "missing linux64",
				Installable: true,
				Fix:         "sysrc linux_enable=YES",
			}, true
		},
	}
	srv.catalogDir.url = dirSrv.URL
	srv.catalogDir.client = dirSrv.Client()
	cat := catalog.New(filepath.Join(root, "catalog"), nil)
	cat.RunsOn = srv.catalogRunsOn
	srv.cat = cat

	mux := http.NewServeMux()
	srv.routes(mux)

	if srv.catalogRunsOn([]string{"linux"}) {
		t.Fatal("catalogRunsOn accepted linux while AllowLinuxContainers is off")
	}

	// Directory excludes linux-only catalog before opt-in.
	dRec := httptest.NewRecorder()
	mux.ServeHTTP(dRec, httptest.NewRequest(http.MethodGet, "/api/catalogs/directory", nil))
	var dList []directoryCatalog
	json.Unmarshal(dRec.Body.Bytes(), &dList)
	if !slices.Equal(dirIDs(dList), []string{"daemonless"}) {
		t.Fatalf("directory before opt-in = %v, want [daemonless]", dirIDs(dList))
	}

	// Enable AllowLinuxContainers.
	eRec := httptest.NewRecorder()
	mux.ServeHTTP(eRec, httptest.NewRequest(http.MethodPut, "/api/settings/linux-containers", strings.NewReader(`{"enabled":true}`)))
	if eRec.Code != http.StatusOK {
		t.Fatalf("enable status = %d: %s", eRec.Code, eRec.Body.String())
	}
	var fbResp linuxContainersResponse
	json.Unmarshal(eRec.Body.Bytes(), &fbResp)
	if !fbResp.Supported || !fbResp.Enabled || fbResp.Ready || !fbResp.CanInstall {
		t.Fatalf("enabled resp = %+v", fbResp)
	}
	if !loadSettings(root).AllowLinuxContainers {
		t.Fatal("settings.json did not persist allow_linux_containers=true")
	}
	if !srv.catalogRunsOn([]string{"linux"}) || !srv.catalogRunsOn([]string{"freebsd"}) {
		t.Fatal("catalogRunsOn should accept both freebsd and linux once enabled")
	}

	// Directory keeps generic Linux app catalogs (such as LinuxServer.io, which
	// require PID 1 / s6-overlay) excluded on FreeBSD, while offering LinuxCompat
	// catalogs (bases-linux) once AllowLinuxContainers is enabled.
	dRec2 := httptest.NewRecorder()
	mux.ServeHTTP(dRec2, httptest.NewRequest(http.MethodGet, "/api/catalogs/directory", nil))
	var dList2 []directoryCatalog
	json.Unmarshal(dRec2.Body.Bytes(), &dList2)
	if !slices.Equal(dirIDs(dList2), []string{"daemonless", "bases-linux"}) {
		t.Fatalf("directory after opt-in = %v, want [daemonless bases-linux]", dirIDs(dList2))
	}
	// Custom directory seeded its own bases-linux URL (catalog.example), never catalog.daemonless.io.
	srcs := cat.Sources()
	if len(srcs) != 1 || srcs[0].ID != "bases-linux" || srcs[0].URL != "https://catalog.example/v1/bases-linux" || srcs[0].Disabled {
		t.Fatalf("seeded sources from custom directory = %+v, want enabled catalog.example bases-linux", srcs)
	}

	// Turning AllowLinuxContainers off disables bases-linux; turning it back on re-enables it.
	offRec := httptest.NewRecorder()
	mux.ServeHTTP(offRec, httptest.NewRequest(http.MethodPut, "/api/settings/linux-containers", bytes.NewBufferString(`{"enabled":false}`)))
	if offRec.Code != http.StatusOK {
		t.Fatalf("PUT disable = %d: %s", offRec.Code, offRec.Body.String())
	}
	if srcsOff := cat.Sources(); len(srcsOff) != 1 || !srcsOff[0].Disabled {
		t.Fatalf("expected bases-linux Disabled=true when Linux is off, got %+v", srcsOff)
	}
	onRec := httptest.NewRecorder()
	mux.ServeHTTP(onRec, httptest.NewRequest(http.MethodPut, "/api/settings/linux-containers", bytes.NewBufferString(`{"enabled":true}`)))
	if onRec.Code != http.StatusOK {
		t.Fatalf("PUT re-enable = %d: %s", onRec.Code, onRec.Body.String())
	}
	if srcsOn := cat.Sources(); len(srcsOn) != 1 || srcsOn[0].Disabled {
		t.Fatalf("expected bases-linux Disabled=false when Linux is re-enabled, got %+v", srcsOn)
	}

	// FJORD_CATALOG_DIRECTORY=none adds nothing at all.
	noneRoot := t.TempDir()
	noneCat := catalog.New(filepath.Join(noneRoot, "catalog"), nil)
	noneSrv := &server{
		fjordRoot:      noneRoot,
		backends:       map[string]engine.Backend{"podman": &planTestBackend{caps: engine.Capabilities{LinuxCompat: true}}},
		defEngine:      "podman",
		hostOSOverride: "freebsd",
		cat:            noneCat,
	}
	noneSrv.catalogDir.url = "none"
	noneSrv.allowLinux.Store(true)
	noneSrv.ensureLinuxBasesCatalog()
	if got := noneCat.Sources(); len(got) != 0 {
		t.Fatalf("directory=none seeded unexpected sources: %+v", got)
	}

	// Once Linuxulator check is OK, ready=true.
	linuxStatus = doctor.OK
	gRec := httptest.NewRecorder()
	mux.ServeHTTP(gRec, httptest.NewRequest(http.MethodGet, "/api/settings/linux-containers", nil))
	json.Unmarshal(gRec.Body.Bytes(), &fbResp)
	if !fbResp.Ready {
		t.Fatalf("expected ready=true once linuxulator is OK: %+v", fbResp)
	}
}

func TestLinuxCompatPlanInstallSaveAndSetTag(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	appDataDir := filepath.Join(root, "containers")
	if err := updateSettings(root, func(st *savedSettings) {
		st.AppData = []string{appDataDir}
		st.AllowLinuxContainers = true
	}); err != nil {
		t.Fatal(err)
	}

	const plexManifest = `name: plex
services:
  plex:
    image: lscr.io/linuxserver/plex:latest
    ports:
      - "${WEB_PORT}:32400"
x-fjord:
  info:
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      type: port
      default: "32400"
`

	catDir := filepath.Join(root, "catalog")
	srcDir := filepath.Join(catDir, "linuxserver")
	if err := os.MkdirAll(filepath.Join(srcDir, "manifests"), 0o755); err != nil {
		t.Fatal(err)
	}
	rawCat, _ := json.Marshal(map[string]any{
		"os": []string{"linux"},
		"apps": []map[string]any{
			{"id": "plex", "name": "Plex", "image": "lscr.io/linuxserver/plex"},
		},
	})
	os.WriteFile(filepath.Join(srcDir, "catalog.json"), rawCat, 0o644)
	os.WriteFile(filepath.Join(srcDir, "manifests", "plex.yaml"), []byte(plexManifest), 0o644)
	cat := catalog.New(catDir, []catalog.Source{{ID: "linuxserver", Name: "linuxserver", URL: "http://example.invalid/ls"}})

	podmanBe := &planTestBackend{caps: engine.Capabilities{
		RestartPolicies: []string{"unless-stopped"},
		RestartOnExit:   true,
		LinuxCompat:     true,
	}}
	appjailBe := &planTestBackend{caps: engine.Capabilities{
		DirectorBundles: true,
		LinuxCompat:     false,
	}}

	linuxStatus := doctor.Warn
	srv := &server{
		manager: mgr,
		backends: map[string]engine.Backend{
			"podman":  podmanBe,
			"appjail": appjailBe,
		},
		defEngine:      "appjail", // verify Linux-only app prefers podman over appjail
		cat:            cat,
		fjordRoot:      root,
		live:           newLiveStatus(),
		health:         newHealthMonitor(),
		hostOSOverride: "freebsd",
		platformsFn: func(_ context.Context, _ string, tag string) ([]string, error) {
			if tag == "s390x" {
				return []string{"linux/s390x"}, nil
			}
			return []string{"linux/" + runtime.GOARCH}, nil
		},
		checkOneFn: func(_ context.Context, _ doctor.Config, id string) (doctor.Result, bool) {
			if id != "linuxulator" {
				return doctor.Result{}, false
			}
			return doctor.Result{
				ID:          "linuxulator",
				Name:        "Linux binary compatibility (Linuxulator)",
				Status:      linuxStatus,
				Detail:      "missing linux64",
				Installable: true,
				Fix:         "sysrc linux_enable=YES",
			}, true
		},
	}
	srv.allowLinux.Store(true)
	cat.RunsOn = srv.catalogRunsOn

	mux := http.NewServeMux()
	srv.routes(mux)

	// 1. Plan picks podman (skipping appjail), marks linuxCompat, and surfaces linuxulator requirement.
	planRec := httptest.NewRecorder()
	mux.ServeHTTP(planRec, httptest.NewRequest(http.MethodGet, "http://nas.local:3567/api/apps/plex/plan", nil))
	if planRec.Code != http.StatusOK {
		t.Fatalf("plan status = %d: %s", planRec.Code, planRec.Body.String())
	}
	var plan installPlan
	if err := json.Unmarshal(planRec.Body.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Engine != "podman" {
		t.Errorf("plan.Engine = %q, want podman", plan.Engine)
	}
	if !plan.LinuxCompat {
		t.Error("expected plan.LinuxCompat = true")
	}
	if len(plan.MissingRequires) != 1 || plan.MissingRequires[0].ID != "linuxulator" {
		t.Fatalf("plan.MissingRequires = %+v, want linuxulator", plan.MissingRequires)
	}

	// 1b. Explicitly requesting appjail at plan time is rejected with 400.
	ajPlanRec := httptest.NewRecorder()
	mux.ServeHTTP(ajPlanRec, httptest.NewRequest(http.MethodGet, "http://nas.local:3567/api/apps/plex/plan?engine=appjail", nil))
	if ajPlanRec.Code != http.StatusBadRequest {
		t.Fatalf("appjail plan status = %d, want 400: %s", ajPlanRec.Code, ajPlanRec.Body.String())
	}

	// 2. AppJail install is explicitly refused for linux/* apps.
	ajReq := plan.installRequest
	ajReq.Engine = "appjail"
	ajBody, _ := json.Marshal(ajReq)
	ajRec := httptest.NewRecorder()
	mux.ServeHTTP(ajRec, httptest.NewRequest(http.MethodPost, "http://nas.local:3567/api/apps/install", bytes.NewReader(ajBody)))
	if ajRec.Code != http.StatusBadRequest {
		t.Fatalf("appjail install status = %d, want 400: %s", ajRec.Code, ajRec.Body.String())
	}

	// 3. Unmet linuxulator refuses podman install with 409.
	instReq := plan.installRequest
	startFalse := false
	instReq.Start = &startFalse
	instBody, _ := json.Marshal(instReq)
	blockedRec := httptest.NewRecorder()
	mux.ServeHTTP(blockedRec, httptest.NewRequest(http.MethodPost, "http://nas.local:3567/api/apps/install", bytes.NewReader(instBody)))
	if blockedRec.Code != http.StatusConflict {
		t.Fatalf("unmet linuxulator install status = %d, want 409: %s", blockedRec.Code, blockedRec.Body.String())
	}

	// 4. Enable linuxulator -> install succeeds and injects platform: linux/<arch>.
	linuxStatus = doctor.OK
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, httptest.NewRequest(http.MethodPost, "http://nas.local:3567/api/apps/install", bytes.NewReader(instBody)))
	if okRec.Code != http.StatusOK {
		t.Fatalf("install status = %d: %s", okRec.Code, okRec.Body.String())
	}
	st, err := mgr.Get("plex")
	if err != nil {
		t.Fatalf("mgr.Get(plex): %v", err)
	}
	svcs := composepkg.ParseServices(st.Compose, st.EnvMap())
	wantPlat := "linux/" + runtime.GOARCH
	if len(svcs) != 1 || svcs[0].Platform != wantPlat {
		t.Fatalf("installed service platform = %+v, want %q\ncompose:\n%s", svcs, wantPlat, st.Compose)
	}

	// 5. Stack detail reports linuxCompat=true.
	detRec := httptest.NewRecorder()
	mux.ServeHTTP(detRec, httptest.NewRequest(http.MethodGet, "http://nas.local:3567/api/stacks/plex", nil))
	if detRec.Code != http.StatusOK {
		t.Fatalf("stack detail status = %d: %s", detRec.Code, detRec.Body.String())
	}
	var det struct {
		LinuxCompat bool `json:"linuxCompat"`
	}
	json.Unmarshal(detRec.Body.Bytes(), &det)
	if !det.LinuxCompat {
		t.Fatal("expected stack detail linuxCompat = true")
	}

	// 6. set-tag allows linux/<arch> on podman and rejects foreign arch.
	retagOK := httptest.NewRecorder()
	mux.ServeHTTP(retagOK, httptest.NewRequest(http.MethodPost, "http://nas.local:3567/api/stacks/plex/set-tag", strings.NewReader(`{"tag":"1.40"}`)))
	if retagOK.Code != http.StatusOK {
		t.Fatalf("set-tag linux/<arch> status = %d: %s", retagOK.Code, retagOK.Body.String())
	}
	retagBad := httptest.NewRecorder()
	mux.ServeHTTP(retagBad, httptest.NewRequest(http.MethodPost, "http://nas.local:3567/api/stacks/plex/set-tag", strings.NewReader(`{"tag":"s390x"}`)))
	if retagBad.Code != http.StatusConflict {
		t.Fatalf("set-tag foreign arch status = %d, want 409: %s", retagBad.Code, retagBad.Body.String())
	}

	// 7. Save on a new BYO compose injects platform: linux/<arch> automatically.
	savePayload, _ := json.Marshal(map[string]any{
		"compose": "services:\n  web:\n    image: lscr.io/linuxserver/nginx:latest\n",
		"env":     "",
		"engine":  "podman",
	})
	saveRec := httptest.NewRecorder()
	mux.ServeHTTP(saveRec, httptest.NewRequest(http.MethodPost, "http://nas.local:3567/api/stacks/byo/save", bytes.NewReader(savePayload)))
	if saveRec.Code != http.StatusOK {
		t.Fatalf("save BYO status = %d: %s", saveRec.Code, saveRec.Body.String())
	}
	byo, err := mgr.Get("byo")
	if err != nil {
		t.Fatal(err)
	}
	byoSvcs := composepkg.ParseServices(byo.Compose, nil)
	if len(byoSvcs) != 1 || byoSvcs[0].Platform != wantPlat {
		t.Fatalf("saved BYO platform = %+v, want %q\ncompose:\n%s", byoSvcs, wantPlat, byo.Compose)
	}
}

func TestRetagForUpdateEnforcesPlatformAndInjectsLinuxPlatform(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))

	podmanBe := &planTestBackend{caps: engine.Capabilities{LinuxCompat: true}}
	srv := &server{
		manager:        mgr,
		backends:       map[string]engine.Backend{"podman": podmanBe},
		defEngine:      "podman",
		fjordRoot:      root,
		hostOSOverride: "freebsd",
		platformsFn: func(_ context.Context, _ string, tag string) ([]string, error) {
			if tag == "s390x" {
				return []string{"linux/s390x"}, nil
			}
			return []string{"linux/" + runtime.GOARCH}, nil
		},
	}
	srv.allowLinux.Store(true)

	// Start with a compose lacking an explicit platform: line.
	st := &stack.Stack{
		Name: "plex",
		Compose: `services:
  plex:
    image: lscr.io/linuxserver/plex:1.39
`,
	}
	if err := mgr.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("plex", &stack.State{Engine: "podman"}); err != nil {
		t.Fatal(err)
	}

	// Foreign-arch tag is rejected by noBuildForRetagOn before mutating compose.yaml.
	if err := srv.retagForUpdate("plex", "plex", "s390x"); err == nil {
		t.Fatal("expected retagForUpdate to reject foreign-arch s390x tag")
	}
	unchanged, err := mgr.Get("plex")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unchanged.Compose, ":1.39") {
		t.Fatalf("rejected retagForUpdate mutated compose:\n%s", unchanged.Compose)
	}

	// Valid Linux-only tag succeeds and ensures platform: linux/<arch> is set.
	if err := srv.retagForUpdate("plex", "plex", "1.40"); err != nil {
		t.Fatalf("retagForUpdate valid linux tag: %v", err)
	}
	updated, err := mgr.Get("plex")
	if err != nil {
		t.Fatal(err)
	}
	svcs := composepkg.ParseServices(updated.Compose, updated.EnvMap())
	wantPlat := "linux/" + runtime.GOARCH
	if len(svcs) != 1 || svcs[0].Image != "lscr.io/linuxserver/plex:1.40" || svcs[0].Platform != wantPlat {
		t.Fatalf("retagForUpdate services = %+v, want image :1.40 and platform %q\ncompose:\n%s", svcs, wantPlat, updated.Compose)
	}
}
