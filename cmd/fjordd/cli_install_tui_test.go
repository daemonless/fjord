package main

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/manifest"
)

func runCLITUIWithSocket(t *testing.T, sockPath string, keystrokes string, noColor, dumbTerm bool, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("FJORD_SOCKET", sockPath)
	t.Setenv("FJORD_URL", "")
	var out, errBuf bytes.Buffer
	client := newCLIClient(strings.NewReader(""), &out, &errBuf)
	client.tuiIO = &installTUIIO{
		in:         strings.NewReader(keystrokes),
		out:        &out,
		sizeFn:     func() (int, int) { return 100, 36 },
		noColor:    noColor,
		dumbTerm:   dumbTerm,
		skipEnrich: true,
	}
	err := client.run(context.Background(), args)
	if err != nil {
		errBuf.WriteString("fjord: " + err.Error() + "\n")
		return 1, out.String(), errBuf.String()
	}
	return 0, out.String(), errBuf.String()
}

func TestCLIInstallTUIFoldNavigationAndEscCancel(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, _ := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":      "radarr",
			"name":    "Radarr",
			"version": "5.14.0",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "version": "5.14.0", "image": "ghcr.io/example/radarr:latest"},
				{"id": "pkg", "label": "pkg", "default": false, "version": "5.14.0", "image": "ghcr.io/example/radarr:pkg"},
			},
		},
	), map[string]string{
		"radarr": radarrPlanManifest,
	}, be, nil)

	// Navigate down to Options fold, expand Options (Space), navigate to Advanced fold,
	// expand Advanced (Space), then press Esc to cancel.
	// Up-front selectable rows for radarr: Name (0), FoldOptions (2), Submit (3).
	keys := strings.Join([]string{
		"\x1b[B", // move from Name -> ▸ Options (skipping non-selectable Defaults summary)
		" ",      // expand Options -> ▾ Options
		"\x1b[A", // wrap/up check
		"\x1b[B", // back to ▾ Options
		"\x1b",   // Esc cancels
	}, "")

	code, out, errStr := runCLITUIWithSocket(t, sockPath, keys, false, false, "install", "radarr")
	if code == 0 {
		t.Fatalf("expected non-zero exit on Esc cancel, got 0")
	}
	if !strings.Contains(errStr, "cancelled") {
		t.Errorf("expected cancelled error, got %q", errStr)
	}
	if !strings.Contains(out, "\x1b[?1049h") || !strings.Contains(out, "\x1b[?1049l") {
		t.Errorf("expected alternate screen enter and exit sequences in output")
	}
	if !strings.Contains(out, "▸ Options") {
		t.Errorf("expected collapsed ▸ Options in initial render")
	}
	if !strings.Contains(out, "▾ Options") || !strings.Contains(out, "▸ Advanced") {
		t.Errorf("expected expanded ▾ Options and nested ▸ Advanced after Space")
	}
	if be.upCalls != 0 {
		t.Errorf("expected 0 Up calls after Esc cancel, got %d", be.upCalls)
	}

	// Ctrl-C also exits cleanly without installing.
	code, outC, _ := runCLITUIWithSocket(t, sockPath, "\x03", false, false, "install", "radarr")
	if code == 0 || !strings.Contains(outC, "\x1b[?1049l") {
		t.Fatalf("expected Ctrl-C to exit alt-screen and fail cleanly, code=%d", code)
	}

	// -y skips the TUI completely even when tuiIO is attached.
	t.Setenv("FJORD_SOCKET", sockPath)
	var yOut, yErr bytes.Buffer
	yClient := newCLIClient(strings.NewReader(""), &yOut, &yErr)
	yClient.tuiIO = &installTUIIO{
		in:         strings.NewReader("\x1b"), // would cancel if TUI opened!
		out:        &yOut,
		skipEnrich: true,
	}
	cfgDir := t.TempDir()
	movDir := t.TempDir()
	if err := yClient.run(context.Background(), []string{
		"install", "radarr", "-y",
		"--path", "CONFIG_PATH=" + cfgDir,
		"--path", "MOVIES_PATH=" + movDir,
	}); err != nil {
		t.Fatalf("-y should bypass TUI and install, got err: %v", err)
	}
	if strings.Contains(yOut.String(), "\x1b[?1049h") {
		t.Errorf("-y must not enter alternate screen")
	}
}

func TestCLIInstallTUIChoiceCyclingLiveReplanAndTouchedPreservation(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, srv, rec := setupCLIInstallServerWithRecorder(t, defaultAppsList(
		map[string]any{
			"id":   "notes",
			"name": "Notes",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/notes:latest"},
			},
		},
	), map[string]string{
		"notes": cliChoiceManifest,
	}, be, nil)

	customData := t.TempDir()

	// Pre-fill --name and --path via CLI flags, then inside TUI:
	// 1. Move down to Database choice (sqlite -> postgres -> external via Right arrow twice).
	// 2. Move down to DB_HOST * ask row, hit Enter, type "pg.internal.test", hit Enter.
	// 3. Move down to [ Install ] and hit Enter.
	// Selectable rows when db=external:
	//   0: Name
	//   1: Database choice
	//   2: DB_HOST * (ask)
	//   (3: Defaults summary - non-selectable)
	//   4: ▸ Options
	//   5: [ Install ]
	keys := strings.Join([]string{
		"\x1b[B",             // Name -> Database choice
		"\x1b[C",             // sqlite -> postgres (triggers live /plan re-query #1)
		"\x1b[C",             // postgres -> external (triggers live /plan re-query #2, exposes DB_HOST ask)
		"\x1b[B",             // Database -> DB_HOST *
		"\r",                 // open inline editor for DB_HOST
		"pg.internal.test\r", // type host and commit
		"\x1b[B",             // DB_HOST -> ▸ Options
		"\x1b[B",             // ▸ Options -> [ Install ]
		"\r",                 // confirm install!
	}, "")

	code, out, errStr := runCLITUIWithSocket(t, sockPath, keys, true, false,
		"install", "notes",
		"--name", "Custom Notes",
		"--path", "DATA_PATH="+customData,
	)
	if code != 0 {
		t.Fatalf("TUI install failed (code=%d): stderr=%q\nout:\n%s", code, errStr, out)
	}

	// Initial CLI /plan + 2 live TUI /plan re-queries = at least 3 /plan calls.
	if got := rec.planCount(); got < 3 {
		t.Errorf("expected at least 3 /plan queries (initial + 2 choice cycles), got %d", got)
	}
	rec.mu.Lock()
	queries := append([]string(nil), rec.planQueries...)
	rec.mu.Unlock()
	sawPostgres := false
	sawExternal := false
	for _, rq := range queries {
		vals, _ := url.ParseQuery(rq)
		for _, ch := range vals["choice"] {
			if ch == "db=postgres" {
				sawPostgres = true
			}
			if ch == "db=external" {
				sawExternal = true
			}
		}
	}
	if !sawPostgres || !sawExternal {
		t.Errorf("expected live /plan queries for db=postgres and db=external, got %v", queries)
	}

	// Verify alternate screen exited BEFORE streamed install output!
	exitIdx := strings.LastIndex(out, "\x1b[?1049l")
	streamIdx := strings.Index(out, "stayed up")
	if exitIdx < 0 || streamIdx < 0 || exitIdx > streamIdx {
		t.Errorf("expected alt-screen exit (%d) before streamed install output (%d)", exitIdx, streamIdx)
	}

	// Verify user-touched --name and --path were preserved across live /plan re-queries!
	st, err := srv.manager.Get("custom-notes")
	if err != nil {
		t.Fatalf("expected stack custom-notes saved: %v", err)
	}
	if st.DisplayName != "Custom Notes" {
		t.Errorf("DisplayName = %q, want Custom Notes", st.DisplayName)
	}
	if st.EnvMap()["DB_HOST"] != "pg.internal.test" {
		t.Errorf("DB_HOST = %q, want pg.internal.test", st.EnvMap()["DB_HOST"])
	}
	if st.EnvMap()["DATA_PATH"] != customData {
		t.Errorf("DATA_PATH = %q, want preserved %q", st.EnvMap()["DATA_PATH"], customData)
	}
}

func TestCLIInstallTUICapabilityGateAndStartAfterInstallCreate(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, _, rec := setupCLIInstallServerWithRecorder(t, defaultAppsList(
		map[string]any{
			"id":   "capapp",
			"name": "CapApp",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/capapp:latest"},
			},
		},
	), map[string]string{
		"capapp": cliCapManifest,
	}, be, nil)

	cfgDir := t.TempDir()

	// Drive state machine step-by-step on installTUI first to assert exact block/button transitions,
	// then run end-to-end through runCLITUIWithSocket!
	// End-to-end keystrokes:
	// Initial rows: Name, Defaults (non-sel), ▸ Options, Capabilities [ ], [ Install ] (blocked).
	// 1. Jump up from Name -> [ Install ] (wraps to bottom!) and hit Enter while blocked -> must NOT submit!
	// 2. Move up to Capabilities, hit Space -> [x] Allow host capabilities!
	// 3. Move up to ▸ Options, hit Space -> expand Options.
	// 4. Move down to ▸ Advanced, hit Space -> expand Advanced.
	// 5. Move down to Start after install, hit Space -> [ ] Off (switches button to [ Create ]!).
	// 6. Move down to [ Create ] and hit Enter -> submits with "noStart": true!
	keys := strings.Join([]string{
		"\x1b[A", // Name -> [ Install ] (wrap to bottom)
		"\r",     // Enter while blocked -> stays in TUI!
		"\x1b[A", // [ Install ] -> Capabilities
		" ",      // approve capabilities
		"\x1b[B", // Capabilities -> [ Install ] (Wait: let's open Options & Advanced instead!)
		"\x1b[A", // back to Capabilities
		"\x1b[A", // Capabilities -> ▸ Options
		" ",      // expand Options
		// Inside Options for capapp:
		//   CONFIG_PATH (path)
		//   Net: capapp (svc_net)
		//   Restart
		//   Keep up to date
		//   ▸ Advanced
		"\x1b[B", // CONFIG_PATH
		"\x1b[B", // Net: capapp
		"\x1b[B", // Restart
		"\x1b[B", // Keep up to date
		"\x1b[B", // ▸ Advanced
		" ",      // expand Advanced
		// Inside Advanced (1 engine):
		//   Custom tag
		//   Start after install
		"\x1b[B", // Custom tag
		"\x1b[B", // Start after install
		" ",      // toggle Start after install -> Off (button becomes [ Create ]!)
		"\x1b[B", // Capabilities
		"\x1b[B", // [ Create ]
		"\r",     // confirm [ Create ]!
	}, "")

	code, out, errStr := runCLITUIWithSocket(t, sockPath, keys, true, false,
		"install", "capapp",
		"--path", "CONFIG_PATH="+cfgDir,
	)
	if code != 0 {
		t.Fatalf("TUI capapp create failed (code=%d): stderr=%q\nout:\n%s", code, errStr, out)
	}
	if !strings.Contains(out, "Blocked: confirm host capabilities above") {
		t.Errorf("expected initial capability block reason in rendered output")
	}
	if !strings.Contains(out, "[ Create ]") {
		t.Errorf("expected [ Create ] button after toggling Start after install off")
	}
	if rec.installCount() != 1 {
		t.Fatalf("expected exactly 1 install request (blocked Enter must not submit), got %d", rec.installCount())
	}
	payload := rec.lastInstallMap(t)
	if payload["start"] != false {
		t.Errorf("expected payload start=false from [ Create ], got %#v", payload["start"])
	}
}

func TestCLIInstallTUINoColorAndDumbTerm(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, _ := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":   "radarr",
			"name": "Radarr",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/radarr:latest"},
			},
		},
	), map[string]string{
		"radarr": radarrPlanManifest,
	}, be, nil)

	sgrRe := regexp.MustCompile(`\x1b\[[0-9;]*m`)

	// NO_COLOR=1: zero SGR color sequences, keeps monochrome markers.
	_, noColorOut, _ := runCLITUIWithSocket(t, sockPath, "q", true, false, "install", "radarr")
	if sgrRe.MatchString(noColorOut) {
		t.Errorf("NO_COLOR output must not contain SGR color sequences:\n%q", noColorOut)
	}
	if !strings.Contains(noColorOut, "▸ Name") || !strings.Contains(noColorOut, "[ Install ]") {
		t.Errorf("NO_COLOR output missing monochrome markers:\n%s", noColorOut)
	}

	// TERM=dumb: zero ANSI escape sequences at all (neither alt-screen nor SGR).
	_, dumbOut, _ := runCLITUIWithSocket(t, sockPath, "q", true, true, "install", "radarr")
	if strings.Contains(dumbOut, "\x1b[") {
		t.Errorf("TERM=dumb output must contain zero ANSI escape sequences:\n%q", dumbOut)
	}
	if !strings.Contains(dumbOut, "> Name") || !strings.Contains(dumbOut, "> Options") {
		t.Errorf("TERM=dumb output missing ASCII markers:\n%s", dumbOut)
	}
}

func TestCLIInstallTUIKeptDataTabCompletionAndRandomMAC(t *testing.T) {
	be := &cliInstallTestBackend{
		nets: []engine.Network{
			{Name: "lan", Driver: "epair", Subnet: "192.168.1.0/24"},
		},
	}
	ajBe := &cliMockDirectorBackend{}
	sockPath, srv, _ := setupCLIInstallServerWithRecorder(t, defaultAppsList(
		map[string]any{
			"id":      "radarr",
			"name":    "Radarr",
			"version": "5.1.0",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "version": "5.1.0", "image": "ghcr.io/example/radarr:latest"},
			},
		},
	), map[string]string{
		"radarr": radarrPlanManifest,
	}, be, map[string]engine.Backend{"appjail": ajBe})

	cniDir := filepath.Join(srv.fjordRoot, "cni")
	if err := os.MkdirAll(cniDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hostnet.UseConflists(cniDir))
	if err := os.WriteFile(filepath.Join(cniDir, "lan.conflist"), []byte(`{"name":"lan","plugins":[{"type":"epair","bridge":"bridge0","ipam":{"type":"dhcp"}}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed newer kept data (v5.4.0 > installing v5.1.0) so TUI auto-defaults freshData=true!
	keptDir := filepath.Join(srv.fjordRoot, "containers", "radarr")
	if err := os.MkdirAll(filepath.Join(keptDir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	recordKept(srv.fjordRoot, keptRecord{
		Path:      keptDir,
		Name:      "radarr",
		AppID:     "radarr",
		Version:   "5.4.0",
		DeletedAt: time.Now().UTC(),
	})

	// Create a directory tree for Tab completion testing.
	mediaParent := t.TempDir()
	cinemaDir := filepath.Join(mediaParent, "cinema-library")
	if err := os.MkdirAll(cinemaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("FJORD_SOCKET", sockPath)
	t.Setenv("FJORD_URL", "")
	var out, errBuf bytes.Buffer
	client := newCLIClient(strings.NewReader(""), &out, &errBuf)

	ctx := context.Background()
	var plan installPlan
	if err := client.doJSON(ctx, "GET", "/api/apps/radarr/plan", nil, &plan); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(plan.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	locs, base := client.fetchStorageSettings(ctx, plan.AppData)
	tui, err := newInstallTUI(ctx, client, cliTUISeed{
		appID:       "radarr",
		req:         plan.installRequest,
		plan:        plan,
		manifest:    m,
		picks:       map[string]string{},
		storageLocs: locs,
		storageBase: base,
	}, &installTUIIO{noColor: true, skipEnrich: true})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Downgrade over newer kept data auto-defaults freshData = true.
	if !tui.freshData {
		t.Errorf("expected freshData=true when installing 5.1.0 over kept 5.4.0")
	}

	// 2. Directory Tab completion resolves unique prefix to trailing-slash path.
	completed, hint := tui.completeDirectory(ctx, filepath.Join(mediaParent, "cin"))
	if completed != cinemaDir+"/" || hint != "" {
		t.Errorf("completeDirectory got (%q, %q), want (%q, \"\")", completed, hint, cinemaDir+"/")
	}

	// 3. Expand Options, switch Net: radarr to lan (DHCP), verify WEB_PORT hides
	// behind explanatory Ports info row, and press 'g' to generate a locally administered MAC.
	tui.showOptions = true
	rows := tui.buildRows()
	netIdx := -1
	for i, r := range rows {
		if r.kind == rowSvcNet && r.key == "radarr" {
			netIdx = i
			break
		}
	}
	if netIdx < 0 {
		t.Fatalf("expected Net: radarr row in Options")
	}
	tui.cursor = netIdx
	// Cycle bridge -> lan
	if _, _, err := tui.handleKey(ctx, tuiKey{kind: keyRight}); err != nil {
		t.Fatal(err)
	}
	if got := tui.interfaces["radarr"][0].Network; got != "lan" {
		t.Fatalf("expected network lan after Right, got %q", got)
	}

	// Re-locate Net: radarr because WEB_PORT was replaced by Ports info row when moving to own-address lan.
	rows = tui.buildRows()
	sawPortsInfo := false
	for i, r := range rows {
		if r.kind == rowInfo && strings.TrimSpace(r.label) == "Ports" && strings.Contains(r.value, "7878") {
			sawPortsInfo = true
		}
		if r.kind == rowSvcNet && r.key == "radarr" {
			tui.cursor = i
		}
	}
	if !sawPortsInfo {
		t.Errorf("expected explanatory Ports info row when web service is on own-address LAN")
	}

	// Press 'g' to generate locally administered MAC (02:xx:xx:xx:xx:xx).
	if _, _, err := tui.handleKey(ctx, tuiKey{kind: keyRune, ch: 'g'}); err != nil {
		t.Fatal(err)
	}
	mac1 := tui.interfaces["radarr"][0].MAC
	if !strings.HasPrefix(mac1, "02:") || len(mac1) != 17 {
		t.Errorf("unexpected generated MAC %q", mac1)
	}
	// Pressing 'g' again when non-blank does not overwrite MAC.
	if _, _, err := tui.handleKey(ctx, tuiKey{kind: keyRune, ch: 'g'}); err != nil {
		t.Fatal(err)
	}
	if got := tui.interfaces["radarr"][0].MAC; got != mac1 {
		t.Errorf("pressing 'g' overwrote existing MAC %q with %q", mac1, got)
	}

	// 4. Expand Advanced and cycle Engine podman -> appjail, verifying live replan.
	tui.showAdvanced = true
	rows = tui.buildRows()
	engIdx := -1
	for i, r := range rows {
		if r.kind == rowEngine {
			engIdx = i
			break
		}
	}
	if engIdx < 0 {
		t.Fatalf("expected Engine row in Advanced when 2 engines registered")
	}
	tui.cursor = engIdx
	if _, _, err := tui.handleKey(ctx, tuiKey{kind: keyRight}); err != nil {
		t.Fatal(err)
	}
	if tui.engine != "appjail" {
		t.Errorf("expected engine cycled to appjail, got %q", tui.engine)
	}
}

const cliProxyAndCapChoiceManifest = `name: mediaweb
services:
  mediaweb:
    image: ghcr.io/example/mediaweb:latest
    ports:
      - "${WEB_PORT}:8090"
    volumes:
      - "${CONFIG_PATH}:/config"
    environment:
      - PUBLIC_URL=${PUBLIC_URL}
      - TRUST_PROXY=${TRUST_PROXY}
x-fjord:
  info:
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      type: port
      default: "18090"
    - name: CONFIG_PATH
      type: path
      default: /containers/mediaweb/config
    - name: PUBLIC_URL
      type: public_url
      optional: true
    - name: TRUST_PROXY
      type: bool
      default: "false"
      behind_proxy: "true"
  choices:
    - id: hw
      kind: part
      label: Acceleration
      default: off
      options:
        - id: off
          label: None
        - id: gpu
          label: GPU
          services: |
            mediaweb:
              image: ghcr.io/example/mediaweb:latest
              devices:
                - /dev/dri:/dev/dri
`

func TestCLIInstallTUINamesBehindProxySizeAndCapRelock(t *testing.T) {
	origSizeFn := registryImageSize
	sizeMu.Lock()
	clear(sizeCache)
	sizeMu.Unlock()
	registryImageSize = func(_ context.Context, _ string) (int64, int, error) {
		return 184 * 1024 * 1024, 5, nil
	}
	t.Cleanup(func() {
		registryImageSize = origSizeFn
		sizeMu.Lock()
		clear(sizeCache)
		sizeMu.Unlock()
	})

	be := &cliInstallTestBackend{}
	sockPath, _ := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":   "mediaweb",
			"name": "MediaWeb",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/mediaweb:latest"},
			},
		},
	), map[string]string{
		"mediaweb": cliProxyAndCapChoiceManifest,
	}, be, nil)

	t.Setenv("FJORD_SOCKET", sockPath)
	t.Setenv("FJORD_URL", "")
	var out, errBuf bytes.Buffer
	client := newCLIClient(strings.NewReader(""), &out, &errBuf)
	ctx := context.Background()

	var plan installPlan
	if err := client.doJSON(ctx, "GET", "/api/apps/mediaweb/plan", nil, &plan); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(plan.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	locs, base := client.fetchStorageSettings(ctx, plan.AppData)
	tui, err := newInstallTUI(ctx, client, cliTUISeed{
		appID:       "mediaweb",
		req:         plan.installRequest,
		plan:        plan,
		manifest:    m,
		picks:       map[string]string{"hw": "off"},
		storageLocs: locs,
		storageBase: base,
	}, &installTUIIO{noColor: true, skipEnrich: false})
	if err != nil {
		t.Fatal(err)
	}

	// Size estimate from /api/apps/size appears in Defaults summary row.
	if tui.downloadLabel != "~184 MB" {
		t.Errorf("downloadLabel = %q, want ~184 MB", tui.downloadLabel)
	}
	rendered := tui.render(180, 30)
	if !strings.Contains(rendered, "~184 MB") {
		t.Errorf("expected ~184 MB in Defaults summary, got:\n%s", rendered)
	}

	// Simulate ready names provider with an already-taken subdomain "taken".
	tui.names = namesView{
		Ready:    true,
		Provider: "caddy",
		Domain:   "apps.example",
		Taken:    []string{"taken"},
	}
	tui.wantName = true
	tui.givenName = "mediaweb"
	tui.syncDerivedState(ctx, false)

	if tui.values["PUBLIC_URL"] != "https://mediaweb.apps.example" {
		t.Errorf("PUBLIC_URL = %q, want https://mediaweb.apps.example", tui.values["PUBLIC_URL"])
	}
	if tui.values["TRUST_PROXY"] != "true" {
		t.Errorf("TRUST_PROXY = %q, want true when behind names provider", tui.values["TRUST_PROXY"])
	}

	// Taken subdomain blocks Install.
	tui.givenName = "taken"
	tui.touchedGivenName = true
	tui.syncDerivedState(ctx, false)
	if got := tui.blockReason(); !strings.Contains(got, "taken.apps.example") {
		t.Errorf("expected taken name block reason, got %q", got)
	}

	// Toggling Open it at off clears behind_proxy and unblocks.
	tui.wantName = false
	tui.wantNameSet = true
	tui.syncDerivedState(ctx, false)
	if tui.values["TRUST_PROXY"] != "false" {
		t.Errorf("TRUST_PROXY = %q, want false when Open it at is turned off", tui.values["TRUST_PROXY"])
	}
	if got := tui.blockReason(); got != "" {
		t.Errorf("unexpected block reason: %q", got)
	}

	// Cycling choice hw=off -> hw=gpu introduces devices (/dev/dri) and locks Capabilities gate.
	tui.cycleChoice(ctx, "hw", 1)
	if len(tui.capabilities) != 1 || tui.capabilities[0] != "devices (/dev/dri)" {
		t.Fatalf("expected devices (/dev/dri) capability after GPU choice, got %v", tui.capabilities)
	}
	if tui.allowCaps {
		t.Errorf("expected allowCaps=false when new capability is introduced")
	}
	if got := tui.blockReason(); !strings.Contains(got, "capabilities") {
		t.Errorf("expected capability block reason, got %q", got)
	}
}

func TestCLIInstallTUIDropdownSelectAndCancel(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, _ := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":      "radarr",
			"name":    "Radarr",
			"version": "7.0.0",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "version": "7.0.0", "image": "ghcr.io/example/radarr:latest"},
				{"id": "develop", "label": "Develop", "version": "7.1.0", "image": "ghcr.io/example/radarr:develop"},
				{"id": "pkg", "label": "Pkg", "version": "7.0.0-pkg", "image": "ghcr.io/example/radarr:pkg"},
			},
		},
	), map[string]string{
		"radarr": radarrPlanManifest,
	}, be, nil)

	t.Setenv("FJORD_SOCKET", sockPath)
	t.Setenv("FJORD_URL", "")
	var out, errBuf bytes.Buffer
	client := newCLIClient(strings.NewReader(""), &out, &errBuf)
	ctx := context.Background()
	var plan installPlan
	if err := client.doJSON(ctx, "GET", "/api/apps/radarr/plan", nil, &plan); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(plan.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	locs, base := client.fetchStorageSettings(ctx, plan.AppData)
	tui, err := newInstallTUI(ctx, client, cliTUISeed{
		appID:       "radarr",
		req:         plan.installRequest,
		plan:        plan,
		manifest:    m,
		storageLocs: locs,
		storageBase: base,
	}, &installTUIIO{noColor: true, skipEnrich: true})
	if err != nil {
		t.Fatal(err)
	}
	tui.showOptions = true
	tui.trains = map[string][]tuiVersionPin{
		"latest":  {{Version: "7.0.0", Tag: "7.0.0"}},
		"develop": {{Version: "7.1.0", Tag: "7.1.0"}},
		"pkg":     {{Version: "7.0.0-pkg", Tag: "pkg-7.0.0"}},
	}
	tui.train = "latest"

	// Move cursor to Version (rowTrain).
	rows := tui.buildRows()
	trainIdx := -1
	for i, r := range rows {
		if r.kind == rowTrain {
			trainIdx = i
			break
		}
	}
	if trainIdx < 0 {
		t.Fatalf("expected rowTrain in built rows")
	}
	tui.cursor = trainIdx

	// Enter opens the pull-down menu instead of immediately cycling.
	if _, _, err := tui.handleKey(ctx, tuiKey{kind: keyEnter}); err != nil {
		t.Fatal(err)
	}
	if tui.dropdown == nil {
		t.Fatalf("expected dropdown to open on Enter")
	}
	if tui.train != "latest" {
		t.Errorf("train changed to %q on open, want latest", tui.train)
	}
	rendered := tui.render(100, 30)
	if !strings.Contains(rendered, "┌") || !strings.Contains(rendered, "develop") || !strings.Contains(rendered, "pkg") {
		t.Errorf("expected bordered dropdown with train options in render:\n%s", rendered)
	}

	// Esc closes without changing selection.
	if _, _, err := tui.handleKey(ctx, tuiKey{kind: keyEsc}); err != nil {
		t.Fatal(err)
	}
	if tui.dropdown != nil {
		t.Fatalf("expected dropdown to close on Esc")
	}
	if tui.train != "latest" {
		t.Errorf("train = %q after Esc, want latest", tui.train)
	}

	// Enter -> Down -> Enter selects the next option ("develop" or "pkg", deterministic sorted order).
	if _, _, err := tui.handleKey(ctx, tuiKey{kind: keyEnter}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tui.handleKey(ctx, tuiKey{kind: keyDown}); err != nil {
		t.Fatal(err)
	}
	want := tui.dropdown.options[tui.dropdown.cursor].value
	if want == "latest" {
		t.Fatalf("expected Down to move to a different train option")
	}
	if _, _, err := tui.handleKey(ctx, tuiKey{kind: keyEnter}); err != nil {
		t.Fatal(err)
	}
	if tui.dropdown != nil {
		t.Fatalf("expected dropdown to close on Enter select")
	}
	if tui.train != want {
		t.Errorf("train = %q after dropdown select, want %q", tui.train, want)
	}
}
