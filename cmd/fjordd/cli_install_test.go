package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/stack"
)

type cliInstallTestBackend struct {
	cliMockBackend
	nets    []engine.Network
	created []string
	dropped []string
}

func (b *cliInstallTestBackend) Networks(context.Context) ([]engine.Network, error) {
	return b.nets, nil
}

func (b *cliInstallTestBackend) NetworkKinds() []engine.NetworkKind {
	return []engine.NetworkKind{{ID: "nat", Label: "bridge"}}
}

func (b *cliInstallTestBackend) CreateNetwork(_ context.Context, spec engine.NetworkSpec) (engine.Network, error) {
	b.mu.Lock()
	b.created = append(b.created, spec.Name)
	b.mu.Unlock()
	return engine.Network{Name: spec.Name, Driver: "bridge", Private: true}, nil
}

func (b *cliInstallTestBackend) RemoveNetwork(_ context.Context, name string, _ bool) error {
	b.mu.Lock()
	b.dropped = append(b.dropped, name)
	b.mu.Unlock()
	return nil
}

func (b *cliInstallTestBackend) ImageRepoDigests(context.Context, string) ([]string, error) {
	return nil, nil
}

type cliMockDirectorBackend struct {
	cliInstallTestBackend
}

func (b *cliMockDirectorBackend) Name() string { return "appjail" }
func (b *cliMockDirectorBackend) Capabilities() engine.Capabilities {
	return engine.Capabilities{
		DirectorBundles: true,
		RestartPolicies: []string{"unless-stopped", "always", "no"},
	}
}

type cliInstallRecorder struct {
	mu          sync.Mutex
	planQueries []string
	installRaw  [][]byte
}

func (r *cliInstallRecorder) record(req *http.Request) {
	if strings.HasSuffix(req.URL.Path, "/plan") {
		r.mu.Lock()
		r.planQueries = append(r.planQueries, req.URL.RawQuery)
		r.mu.Unlock()
		return
	}
	if req.URL.Path == "/api/apps/install" && req.Method == http.MethodPost && req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(b))
		r.mu.Lock()
		r.installRaw = append(r.installRaw, b)
		r.mu.Unlock()
	}
}

func (r *cliInstallRecorder) lastInstallMap(t *testing.T) map[string]any {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.installRaw) == 0 {
		t.Fatal("expected at least one POST /api/apps/install request, got 0")
	}
	var m map[string]any
	if err := json.Unmarshal(r.installRaw[len(r.installRaw)-1], &m); err != nil {
		t.Fatalf("unmarshal recorded install body: %v", err)
	}
	return m
}

func (r *cliInstallRecorder) installCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.installRaw)
}

func (r *cliInstallRecorder) planCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.planQueries)
}

func setupCLIInstallServerWithRecorder(t *testing.T, apps []map[string]any, manifests map[string]string, be *cliInstallTestBackend, extraBackends map[string]engine.Backend) (string, *server, *cliInstallRecorder) {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "fjord-cli-inst-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })

	root := t.TempDir()
	stacksDir := filepath.Join(root, "stacks")
	if err := os.MkdirAll(stacksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	appDataDir := filepath.Join(root, "containers")
	if err := os.MkdirAll(appDataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := updateSettings(root, func(st *savedSettings) {
		st.AppData = []string{appDataDir}
	}); err != nil {
		t.Fatal(err)
	}
	cat := seedTestCatalog(t, root, "default", apps, manifests)
	backends := map[string]engine.Backend{"podman": be}
	for k, v := range extraBackends {
		backends[k] = v
	}
	mgr := stack.NewManager(stacksDir)
	srv := &server{
		manager:   mgr,
		backends:  backends,
		defEngine: "podman",
		cat:       cat,
		fjordRoot: root,
		stacksDir: stacksDir,
		events:    newEventHub(),
		seen:      newFirstSeen(root),
		live:      newLiveStatus(),
	}
	srv.platformsFn = builtHere
	gate, err := newAuthGate(root, ":3567", "password", "")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv.routes(mux)
	gate.routes(mux)
	top := http.NewServeMux()
	top.Handle("/api/", guardMutations(mux))
	top.Handle("/catalog/", mux)

	rec := &cliInstallRecorder{}
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		top.ServeHTTP(w, r)
	})
	handler := guardHost(newHostAllow("localhost", "", ""), gate.wrap(wrapped))

	sockPath := filepath.Join(sockDir, "fjordd.sock")
	go serveLocalSocket(sockPath, handler)
	for range 50 {
		if st, err := os.Stat(sockPath); err == nil && st.Mode().Perm() == 0o600 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return sockPath, srv, rec
}

func setupCLIInstallServer(t *testing.T, apps []map[string]any, manifests map[string]string, be *cliInstallTestBackend, extraBackends map[string]engine.Backend) (string, *server) {
	t.Helper()
	sockPath, srv, _ := setupCLIInstallServerWithRecorder(t, apps, manifests, be, extraBackends)
	return sockPath, srv
}

const cliChoiceManifest = `name: notes
services:
  notes:
    image: ghcr.io/example/notes:latest
    ports:
      - "${WEB_PORT}:8080"
    volumes:
      - "${DATA_PATH}:/data"
    environment:
      - DB_TYPE=${DB_TYPE}
      - DB_HOST=${DB_HOST}
x-fjord:
  info:
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      type: port
      default: "18080"
    - name: DATA_PATH
      type: path
      default: /containers/notes/data
  choices:
    - id: db
      kind: database
      label: Database
      default: sqlite
      options:
        - id: sqlite
          label: SQLite
          env:
            DB_TYPE: sqlite
        - id: postgres
          label: PostgreSQL
          env:
            DB_TYPE: postgres
            DB_HOST: postgres
          services: |
            postgres:
              image: ghcr.io/example/postgres:16
        - id: external
          label: External PostgreSQL
          env:
            DB_TYPE: postgres
          ask:
            - name: DB_HOST
              label: Database host
              type: string
`

const cliMultiSvcManifest = `name: webapp
services:
  web:
    image: ghcr.io/example/web:latest
    network_mode: host
    volumes:
      - "${CONFIG_PATH}:/config"
  db:
    image: ghcr.io/example/db:latest
    volumes:
      - "${DB_PATH}:/var/lib/db"
x-fjord:
  info:
    web_port: "8080"
  networking:
    web: default
    db: private
  variables:
    - name: CONFIG_PATH
      type: path
      default: /containers/webapp/config
    - name: DB_PATH
      type: path
      default: /containers/webapp/db
`

const cliRequiredAndDomainManifest = `name: pocket
services:
  pocket:
    image: ghcr.io/example/pocket:latest
    ports:
      - "${WEB_PORT}:1411"
    volumes:
      - "${CONFIG_PATH}:/config"
    environment:
      - API_TOKEN=${API_TOKEN}
      - PUBLIC_URL=${PUBLIC_URL}
x-fjord:
  info:
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      type: port
      default: "11411"
    - name: CONFIG_PATH
      type: path
      default: /containers/pocket/config
    - name: API_TOKEN
      type: secret
      generate: false
    - name: PUBLIC_URL
      type: public_url
      needs: domain
`

const cliCapManifest = `name: capapp
services:
  capapp:
    image: ghcr.io/example/capapp:latest
    privileged: true
    volumes:
      - "${CONFIG_PATH}:/config"
x-fjord:
  info:
    web_port: "9090"
  variables:
    - name: CONFIG_PATH
      type: path
      default: /containers/capapp/config
`

const cliMissingAndCapManifest = `name: authapp
services:
  authapp:
    image: ghcr.io/example/authapp:latest
    privileged: true
    volumes:
      - "${CONFIG_PATH}:/config"
    environment:
      - APP_URL=${APP_URL}
x-fjord:
  info:
    web_port: "1411"
  variables:
    - name: CONFIG_PATH
      type: path
      default: /containers/authapp/config
    - name: APP_URL
      type: public_url
      needs: domain
`

func defaultAppsList(entries ...map[string]any) []map[string]any {
	return entries
}

func TestCLIInstallPlanHumanAndJSON(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, _ := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":   "pocket",
			"name": "Pocket",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/pocket:latest"},
			},
		},
	), map[string]string{
		"pocket": cliRequiredAndDomainManifest,
	}, be, nil)

	code, _, errStr := runCLIWithSocket(t, sockPath, "", "install", "pocket", "--json")
	if code == 0 || !strings.Contains(errStr, "use --plan --json") {
		t.Fatalf("expected --json error, got code=%d stderr=%q", code, errStr)
	}

	code, out, errStr := runCLIWithSocket(t, sockPath, "", "install", "pocket", "--plan", "--catalog", "default")
	if code != 0 {
		t.Fatalf("install --plan failed (code=%d): stderr=%q", code, errStr)
	}
	if !strings.Contains(out, "App:") || !strings.Contains(out, "pocket") || !strings.Contains(out, "Missing: API_TOKEN, PUBLIC_URL") {
		t.Fatalf("unexpected human plan output:\n%s", out)
	}

	code, out, errStr = runCLIWithSocket(t, sockPath, "", "install", "pocket", "--plan", "--json", "--catalog", "default")
	if code != 0 {
		t.Fatalf("install --plan --json failed (code=%d): stderr=%q", code, errStr)
	}
	var got cliPlanOutput
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("unmarshal plan JSON: %v\n%s", err, out)
	}
	if got.AppID != "pocket" || got.Catalog != "default" {
		t.Errorf("app_id=%q catalog=%q", got.AppID, got.Catalog)
	}
	if !reflect.DeepEqual(got.Missing, []string{"API_TOKEN", "PUBLIC_URL"}) {
		t.Errorf("missing = %v, want [API_TOKEN PUBLIC_URL]", got.Missing)
	}
	if len(got.Variables) != 4 {
		t.Fatalf("variables len = %d, want 4", len(got.Variables))
	}
	if !got.Variables[2].Required || got.Variables[2].Level != "primary" {
		t.Errorf("API_TOKEN variable = %+v, want required=true level=primary", got.Variables[2])
	}
	if len(got.Interfaces) != 1 {
		t.Errorf("interfaces len = %d, want 1", len(got.Interfaces))
	}
	if be.upCalls != 0 {
		t.Errorf("be.upCalls = %d, want 0", be.upCalls)
	}
}

func TestCLIInstallNoStartFlag(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, srv, rec := setupCLIInstallServerWithRecorder(t, defaultAppsList(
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

	code, humanOut, errStr := runCLIWithSocket(t, sockPath, "", "install", "radarr", "--plan", "--no-start")
	if code != 0 {
		t.Fatalf("install --plan --no-start failed: %s", errStr)
	}
	if !strings.Contains(humanOut, "--no-start") {
		t.Errorf("expected --no-start in human plan output:\n%s", humanOut)
	}

	code, jsonOut, errStr := runCLIWithSocket(t, sockPath, "", "install", "radarr", "--plan", "--json", "--no-start")
	if code != 0 {
		t.Fatalf("install --plan --json --no-start failed: %s", errStr)
	}
	var planOut cliPlanOutput
	if err := json.Unmarshal([]byte(jsonOut), &planOut); err != nil {
		t.Fatal(err)
	}
	if planOut.Request.Start == nil || *planOut.Request.Start {
		t.Errorf("plan request.start = %v, want false", planOut.Request.Start)
	}

	cfgDir := t.TempDir()
	moviesDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srv.fjordRoot, "containers", "radarr"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "radarr",
		"--path", "CONFIG_PATH="+cfgDir,
		"--path", "MOVIES_PATH="+moviesDir,
		"--no-start",
	)
	if code != 0 {
		t.Fatalf("install --no-start failed (code=%d): %s", code, errStr)
	}
	payload := rec.lastInstallMap(t)
	if payload["start"] != false {
		t.Errorf("POST /api/apps/install payload start = %#v, want false", payload["start"])
	}
}

func TestCLIInstallPathFlags(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, srv := setupCLIInstallServer(t, defaultAppsList(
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

	d1 := t.TempDir()
	d2 := t.TempDir()

	code, _, errStr := runCLIWithSocket(t, sockPath, "", "install", "radarr", "--path", "WEB_PORT="+d1)
	if code == 0 || !strings.Contains(errStr, "not path") {
		t.Fatalf("expected non-path rejection, got code=%d stderr=%q", code, errStr)
	}

	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "radarr", "--path", "NOPE="+d1)
	if code == 0 || !strings.Contains(errStr, "unknown variable") {
		t.Fatalf("expected unknown variable rejection, got code=%d stderr=%q", code, errStr)
	}

	if err := os.MkdirAll(filepath.Join(srv.fjordRoot, "containers", "radarr", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "radarr",
		"--path", "MOVIES_PATH="+d1,
		"--path", "MOVIES_PATH="+d2,
	)
	if code != 0 {
		t.Fatalf("install with multi --path failed (code=%d): stderr=%q", code, errStr)
	}
	st, err := srv.manager.Get("radarr")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.Compose, d1) || !strings.Contains(st.Compose, d2) {
		t.Errorf("saved compose missing multi-folder mounts:\n%s", st.Compose)
	}
}

func TestCLIInstallChoicesAndAsk(t *testing.T) {
	be := &cliInstallTestBackend{}
	ajBe := &cliMockDirectorBackend{}
	sockPath, srv := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":   "notes",
			"name": "Notes",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/notes:latest"},
			},
		},
	), map[string]string{
		"notes": cliChoiceManifest,
	}, be, map[string]engine.Backend{"appjail": ajBe})

	code, _, errStr := runCLIWithSocket(t, sockPath, "", "install", "notes", "--choice", "bogus=sqlite")
	if code == 0 || !strings.Contains(errStr, "valid choices: db") {
		t.Fatalf("expected valid choices error, got code=%d stderr=%q", code, errStr)
	}

	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "notes", "--choice", "db=mysql")
	if code == 0 || !strings.Contains(errStr, "valid options: sqlite, postgres, external") {
		t.Fatalf("expected valid options error, got code=%d stderr=%q", code, errStr)
	}

	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "notes", "--engine", "appjail", "--choice", "db=postgres")
	if code == 0 || !strings.Contains(errStr, "not supported on appjail") {
		t.Fatalf("expected director refusal, got code=%d stderr=%q", code, errStr)
	}

	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "notes", "--choice", "db=external")
	if code == 0 || !strings.Contains(errStr, "missing required settings: DB_HOST") {
		t.Fatalf("expected missing DB_HOST error, got code=%d stderr=%q", code, errStr)
	}
	if be.upCalls != 0 {
		t.Fatalf("be.upCalls = %d, want 0", be.upCalls)
	}

	if err := os.MkdirAll(filepath.Join(srv.fjordRoot, "containers", "notes-ext", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "notes",
		"--name", "Notes Ext",
		"--choice", "db=external",
		"--set", "DB_HOST=db.lan.test",
	)
	if code != 0 {
		t.Fatalf("install external choice failed (code=%d): stderr=%q", code, errStr)
	}
	st, err := srv.manager.Get("notes-ext")
	if err != nil {
		t.Fatal(err)
	}
	if st.EnvMap()["DB_HOST"] != "db.lan.test" || st.EnvMap()["DB_TYPE"] != "postgres" {
		t.Errorf("unexpected env: %v", st.EnvMap())
	}

	if err := os.MkdirAll(filepath.Join(srv.fjordRoot, "containers", "notes-pg", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "notes",
		"--name", "Notes PG",
		"--choice", "db=postgres",
	)
	if code != 0 {
		t.Fatalf("install postgres choice failed (code=%d): stderr=%q", code, errStr)
	}
	pgStack, err := srv.manager.Get("notes-pg")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pgStack.Compose, "postgres:") {
		t.Errorf("expected postgres service in compose:\n%s", pgStack.Compose)
	}
}

func TestCLIInstallServiceNetAndCIDR(t *testing.T) {
	be := &cliInstallTestBackend{
		nets: []engine.Network{
			{Name: "lan", Driver: "epair", Subnet: "192.168.1.0/24"},
		},
	}
	sockPath, srv := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":   "webapp",
			"name": "Webapp",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/web:latest"},
			},
		},
	), map[string]string{
		"webapp": cliMultiSvcManifest,
	}, be, nil)

	cniDir := filepath.Join(srv.fjordRoot, "cni")
	if err := os.MkdirAll(cniDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hostnet.UseConflists(cniDir))
	if err := os.WriteFile(filepath.Join(cniDir, "lan.conflist"), []byte(`{"name":"lan","plugins":[{"type":"epair","bridge":"bridge0","ipam":{"type":"host-local"}}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	code, _, errStr := runCLIWithSocket(t, sockPath, "", "install", "webapp", "--service-net", "nope=lan")
	if code == 0 || !strings.Contains(errStr, "unknown service") {
		t.Fatalf("expected unknown service error, got code=%d stderr=%q", code, errStr)
	}

	// CIDR in --ip is normalized cleanly.
	code, cidrOut, errStr := runCLIWithSocket(t, sockPath, "", "install", "webapp", "--plan", "--json",
		"--network", "lan",
		"--ip", "192.168.1.44/24",
	)
	if code != 0 {
		t.Fatalf("plan with CIDR --ip failed: %s", errStr)
	}
	var cidrPlan cliPlanOutput
	if err := json.Unmarshal([]byte(cidrOut), &cidrPlan); err != nil {
		t.Fatal(err)
	}
	if len(cidrPlan.Request.Networks) == 0 || cidrPlan.Request.Networks[0].IP != "192.168.1.44" {
		t.Errorf("expected normalized IP 192.168.1.44, got %+v", cidrPlan.Request.Networks)
	}

	code, out, errStr := runCLIWithSocket(t, sockPath, "", "install", "webapp", "--plan", "--json",
		"--service-net", "web=lan:192.168.1.50,fd00::50",
		"--service-net", "db=private",
	)
	if code != 0 {
		t.Fatalf("plan with --service-net failed (code=%d): stderr=%q", code, errStr)
	}
	var planOut cliPlanOutput
	if err := json.Unmarshal([]byte(out), &planOut); err != nil {
		t.Fatal(err)
	}
	if len(planOut.Capabilities) != 0 {
		t.Errorf("expected offHost to clear network_mode: host capability, got %v", planOut.Capabilities)
	}
	if planOut.Request.Network != "" {
		t.Errorf("expected request.network cleared, got %q", planOut.Request.Network)
	}
	if len(planOut.Request.Networks) != 2 ||
		planOut.Request.Networks[0].Service != "web" ||
		planOut.Request.Networks[0].IP != "192.168.1.50" ||
		planOut.Request.Networks[0].IP6 != "fd00::50" ||
		planOut.Request.Networks[1].Service != "db" ||
		planOut.Request.Networks[1].Network != "private" {
		t.Errorf("unexpected request.networks: %+v", planOut.Request.Networks)
	}

	for _, sub := range []string{"config", "db"} {
		if err := os.MkdirAll(filepath.Join(srv.fjordRoot, "containers", "webapp", sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "webapp",
		"--service-net", "web=lan:192.168.1.50",
		"--service-net", "db=private",
	)
	if code != 0 {
		t.Fatalf("install with --service-net failed (code=%d): stderr=%q", code, errStr)
	}
	st, err := srv.manager.Get("webapp")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.Compose, "192.168.1.50") {
		t.Errorf("expected pinned IP in compose:\n%s", st.Compose)
	}
}

func TestCLIInstallRestartAutoUpdateFreshKeptDataAndStackTag(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, srv := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":   "radarr",
			"name": "Radarr",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/radarr:latest"},
			},
		},
		map[string]any{
			"id":    "immich",
			"name":  "Immich",
			"class": "stack",
			"variants": []map[string]any{
				{"id": "pkg", "label": "pkg", "default": true, "image": "ghcr.io/daemonless/immich-server:pkg"},
			},
		},
	), map[string]string{
		"radarr": radarrPlanManifest,
		"immich": immichPlanManifest,
	}, be, nil)

	for _, bad := range []string{"bogus", "on-failure:-1", "always:2", "on-failure:abc"} {
		code, _, _ := runCLIWithSocket(t, sockPath, "", "install", "radarr", "--plan", "--restart", bad)
		if code == 0 {
			t.Errorf("expected invalid --restart %q to fail", bad)
		}
	}

	code, out, errStr := runCLIWithSocket(t, sockPath, "", "install", "radarr", "--plan", "--json", "--restart", "on-failure")
	if code != 0 {
		t.Fatalf("plan bare on-failure failed: %s", errStr)
	}
	var barePlan cliPlanOutput
	if err := json.Unmarshal([]byte(out), &barePlan); err != nil {
		t.Fatal(err)
	}
	if barePlan.Request.Restart == nil || barePlan.Request.Restart.Policy != "on-failure" || barePlan.Request.Restart.Retries != 5 {
		t.Errorf("bare on-failure got %+v, want retries=5", barePlan.Request.Restart)
	}

	keptDir := filepath.Join(srv.fjordRoot, "containers", "radarr")
	if err := os.MkdirAll(filepath.Join(keptDir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	recordKept(srv.fjordRoot, keptRecord{
		Path:      keptDir,
		Name:      "radarr",
		AppID:     "radarr",
		Version:   "5.2.0",
		DeletedAt: time.Now().UTC(),
	})

	moviesDir := t.TempDir()
	code, out, errStr = runCLIWithSocket(t, sockPath, "", "install", "radarr", "--plan", "--json",
		"--set", "MOVIES_PATH="+moviesDir,
		"--restart", "on-failure:3",
		"--auto-update",
		"--fresh-data",
	)
	if code != 0 {
		t.Fatalf("plan failed (code=%d): stderr=%q", code, errStr)
	}
	var p cliPlanOutput
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatal(err)
	}
	if p.KeptData == nil || p.KeptData.Path != keptDir || p.KeptData.Version != "5.2.0" {
		t.Errorf("keptData = %+v, want path=%s version=5.2.0", p.KeptData, keptDir)
	}
	if p.Request.Restart == nil || p.Request.Restart.Policy != "on-failure" || p.Request.Restart.Retries != 3 {
		t.Errorf("restart = %+v, want on-failure:3", p.Request.Restart)
	}
	if p.Request.KeepUpToDate == nil || !*p.Request.KeepUpToDate {
		t.Errorf("keepUpToDate = %v, want true", p.Request.KeepUpToDate)
	}
	if !p.Request.FreshData {
		t.Errorf("freshData = false, want true")
	}

	code, out, errStr = runCLIWithSocket(t, sockPath, "", "install", "radarr", "--plan", "--json", "--auto-update=false")
	if code != 0 {
		t.Fatalf("plan --auto-update=false failed: %s", errStr)
	}
	var pOff cliPlanOutput
	if err := json.Unmarshal([]byte(out), &pOff); err != nil {
		t.Fatal(err)
	}
	if pOff.Request.KeepUpToDate == nil || *pOff.Request.KeepUpToDate {
		t.Errorf("keepUpToDate = %v, want false", pOff.Request.KeepUpToDate)
	}

	code, out, errStr = runCLIWithSocket(t, sockPath, "", "install", "immich", "--plan", "--json", "--tag", "v1.120.0")
	if code != 0 {
		t.Fatalf("plan stack --tag failed: %s", errStr)
	}
	var stackPlan cliPlanOutput
	if err := json.Unmarshal([]byte(out), &stackPlan); err != nil {
		t.Fatal(err)
	}
	if stackPlan.Request.Tag != "" {
		t.Errorf("stack request.tag = %q, want empty", stackPlan.Request.Tag)
	}
	if stackPlan.Request.Values["IMMICH_TAG"] != "v1.120.0" {
		t.Errorf("IMMICH_TAG = %q, want v1.120.0", stackPlan.Request.Values["IMMICH_TAG"])
	}

	cfgDir := t.TempDir()
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "radarr",
		"--path", "CONFIG_PATH="+cfgDir,
		"--set", "MOVIES_PATH="+moviesDir,
		"--restart", "on-failure:3",
		"--auto-update=false",
		"--fresh-data",
	)
	if code != 0 {
		t.Fatalf("install --fresh-data failed (code=%d): stderr=%q", code, errStr)
	}
	st, err := srv.manager.Get("radarr")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.Compose, "on-failure:3") {
		t.Errorf("saved compose missing on-failure:3:\n%s", st.Compose)
	}
	entries, err := os.ReadDir(filepath.Join(srv.fjordRoot, "containers"))
	if err != nil {
		t.Fatal(err)
	}
	foundAside := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "radarr.kept-") {
			foundAside = true
			break
		}
	}
	if !foundAside {
		t.Errorf("expected radarr.kept-* directory after --fresh-data")
	}
}

func TestCLIInstallMissingRequiredAndNeedsDomain(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, srv := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":   "pocket",
			"name": "Pocket",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/pocket:latest"},
			},
		},
		map[string]any{
			"id":   "authapp",
			"name": "AuthApp",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/authapp:latest"},
			},
		},
	), map[string]string{
		"pocket":  cliRequiredAndDomainManifest,
		"authapp": cliMissingAndCapManifest,
	}, be, nil)

	code, _, errStr := runCLIWithSocket(t, sockPath, "", "install", "pocket")
	if code == 0 || !strings.Contains(errStr, "missing required settings:") || !strings.Contains(errStr, "--set API_TOKEN=...") {
		t.Fatalf("expected missing required error with --set hint, got code=%d stderr=%q", code, errStr)
	}

	// Combined missing required variable + host capabilities in a single actionable error.
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "authapp")
	if code == 0 ||
		!strings.Contains(errStr, "missing required settings: APP_URL (pass --set APP_URL=...)") ||
		!strings.Contains(errStr, "host capabilities privileged: true (pass --allow-capabilities or --yes)") {
		t.Fatalf("expected combined missing+capabilities error, got code=%d stderr=%q", code, errStr)
	}

	code, planJSON, errStr := runCLIWithSocket(t, sockPath, "", "install", "pocket", "--plan", "--json",
		"--set", "API_TOKEN=super-secret-token",
		"--set", "PUBLIC_URL=http://auth.apps.example",
	)
	if code != 0 {
		t.Fatalf("plan --json failed: %s", errStr)
	}
	if strings.Contains(planJSON, "super-secret-token") {
		t.Errorf("secret leaked in --plan --json output:\n%s", planJSON)
	}
	var badDomainPlan cliPlanOutput
	if err := json.Unmarshal([]byte(planJSON), &badDomainPlan); err != nil {
		t.Fatal(err)
	}
	if badDomainPlan.Request.Values["API_TOKEN"] != "<redacted>" {
		t.Errorf("Request.Values[API_TOKEN] = %q, want <redacted>", badDomainPlan.Request.Values["API_TOKEN"])
	}
	if len(badDomainPlan.Invalid) == 0 || !strings.Contains(badDomainPlan.Invalid[0], "PUBLIC_URL") {
		t.Errorf("Invalid = %v, want PUBLIC_URL domain issue", badDomainPlan.Invalid)
	}

	for _, badURL := range []string{"http://auth.apps.example", "https://192.0.2.5", "https://localhost"} {
		code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "pocket",
			"--set", "API_TOKEN=tok123",
			"--set", "PUBLIC_URL="+badURL,
		)
		if code == 0 || !strings.Contains(errStr, "--set PUBLIC_URL=") {
			t.Fatalf("expected domain rejection for %q, got code=%d stderr=%q", badURL, code, errStr)
		}
	}
	if be.upCalls != 0 {
		t.Fatalf("be.upCalls = %d, want 0 after pre-flight failures", be.upCalls)
	}

	if err := os.MkdirAll(filepath.Join(srv.fjordRoot, "containers", "pocket", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "pocket",
		"--set", "API_TOKEN=tok123",
		"--set", "PUBLIC_URL=https://auth.apps.example",
	)
	if code != 0 {
		t.Fatalf("install with valid domain failed (code=%d): stderr=%q", code, errStr)
	}
	if be.upCalls != 1 {
		t.Errorf("be.upCalls = %d, want 1", be.upCalls)
	}
}

func TestCLIInstallCapabilitiesGate(t *testing.T) {
	be := &cliInstallTestBackend{}
	sockPath, srv := setupCLIInstallServer(t, defaultAppsList(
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

	code, _, errStr := runCLIWithSocket(t, sockPath, "", "install", "capapp")
	if code == 0 || !strings.Contains(errStr, "privileged: true") || !strings.Contains(errStr, "--allow-capabilities") {
		t.Fatalf("expected capability gate error, got code=%d stderr=%q", code, errStr)
	}
	if be.upCalls != 0 {
		t.Fatalf("be.upCalls = %d, want 0", be.upCalls)
	}

	if err := os.MkdirAll(filepath.Join(srv.fjordRoot, "containers", "capapp-1", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "capapp", "--name", "capapp-1", "--allow-capabilities")
	if code != 0 {
		t.Fatalf("install --allow-capabilities failed (code=%d): stderr=%q", code, errStr)
	}
	if be.upCalls != 1 {
		t.Errorf("be.upCalls = %d, want 1", be.upCalls)
	}

	if err := os.MkdirAll(filepath.Join(srv.fjordRoot, "containers", "capapp-2", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "capapp", "--name", "capapp-2", "-y")
	if code != 0 {
		t.Fatalf("install -y failed (code=%d): stderr=%q", code, errStr)
	}
	if be.upCalls != 2 {
		t.Errorf("be.upCalls = %d, want 2", be.upCalls)
	}
}

func TestCLIInstallRequiresGateAndPlanJSON(t *testing.T) {
	const reqManifest = `name: unifi
services:
  app:
    image: ghcr.io/example/unifi:latest
    ports:
      - "${WEB_PORT}:8443"
x-fjord:
  info:
    web_port: "${WEB_PORT}"
  requires:
    - linuxulator
  variables:
    - name: WEB_PORT
      type: port
      default: "18443"
`
	be := &cliInstallTestBackend{}
	sockPath, srv := setupCLIInstallServer(t, defaultAppsList(
		map[string]any{
			"id":   "unifi",
			"name": "UniFi",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/unifi:latest"},
			},
		},
	), map[string]string{
		"unifi": reqManifest,
	}, be, nil)

	srv.checkOneFn = func(_ context.Context, _ doctor.Config, id string) (doctor.Result, bool) {
		if id == "linuxulator" {
			return doctor.Result{
				ID:          "linuxulator",
				Name:        "Linux binary compatibility (Linuxulator)",
				Status:      doctor.Warn,
				Detail:      "missing kernel modules: linux64",
				Installable: true,
				Fix:         "sysrc linux_enable=YES\nservice linux start",
			}, true
		}
		return doctor.Result{}, false
	}

	code, planOut, errStr := runCLIWithSocket(t, sockPath, "", "install", "unifi", "--plan", "--json")
	if code != 0 {
		t.Fatalf("install --plan --json failed (code=%d): stderr=%q", code, errStr)
	}
	var got cliPlanOutput
	if err := json.Unmarshal([]byte(planOut), &got); err != nil {
		t.Fatalf("unmarshal cliPlanOutput: %v\n%s", err, planOut)
	}
	if len(got.MissingRequires) != 1 || got.MissingRequires[0].ID != "linuxulator" || !got.MissingRequires[0].CanInstall {
		t.Fatalf("missingRequires = %+v, want linuxulator", got.MissingRequires)
	}

	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "unifi", "-y")
	if code == 0 || !strings.Contains(errStr, "fjord checks --fix linuxulator") {
		t.Fatalf("expected non-TTY error with fjord checks --fix hint, got code=%d stderr=%q", code, errStr)
	}
	if be.upCalls != 0 {
		t.Fatalf("be.upCalls = %d, want 0", be.upCalls)
	}
}

func TestCLIInstallGPUDefaultsAndFlags(t *testing.T) {
	origDetect := detectGPUFn
	t.Cleanup(func() { detectGPUFn = origDetect })

	const optGPUManifest = `name: birdnet
services:
  app:
    image: ghcr.io/example/birdnet:latest
    ports:
      - "${WEB_PORT}:8080"
x-fjord:
  info:
    web_port: "${WEB_PORT}"
  hardware:
    gpu:
      mode: optional
      vendors:
        - intel
  variables:
    - name: WEB_PORT
      type: port
      default: "18080"
`
	const reqGPUManifest = `name: frigate
services:
  app:
    image: ghcr.io/example/frigate:latest
    ports:
      - "${WEB_PORT}:5000"
x-fjord:
  info:
    web_port: "${WEB_PORT}"
  hardware:
    gpu:
      mode: required
  variables:
    - name: WEB_PORT
      type: port
      default: "15000"
`
	const noGPUManifest = `name: plain
services:
  app:
    image: ghcr.io/example/plain:latest
    ports:
      - "${WEB_PORT}:8080"
x-fjord:
  info:
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      type: port
      default: "18081"
`

	apps := defaultAppsList(
		map[string]any{
			"id":   "birdnet",
			"name": "BirdNET",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/birdnet:latest"},
			},
		},
		map[string]any{
			"id":   "frigate",
			"name": "Frigate",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/frigate:latest"},
			},
		},
		map[string]any{
			"id":   "plain",
			"name": "Plain",
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/example/plain:latest"},
			},
		},
	)
	manifests := map[string]string{
		"birdnet": optGPUManifest,
		"frigate": reqGPUManifest,
		"plain":   noGPUManifest,
	}

	detectGPUFn = func() doctor.GPUInfo {
		return doctor.GPUInfo{
			Available: true,
			Hardware:  true,
			Vendor:    "Intel",
			Devices:   []string{"/dev/dri/renderD128", "/dev/drm/128"},
			GIDs:      []int{44},
		}
	}

	be := &cliInstallTestBackend{}
	sockPath, srv, rec := setupCLIInstallServerWithRecorder(t, apps, manifests, be, nil)
	// GPU passthrough on Podman is Linux-only (FreeBSD gates GPU to AppJail).
	srv.hostOSOverride = "linux"
	srv.platformsFn = func(context.Context, string, string) ([]string, error) {
		return []string{"linux/" + runtime.GOARCH}, nil
	}

	// 1. --plan --json reports GPU host capability by default when compatible GPU is detected.
	code, planOut, errStr := runCLIWithSocket(t, sockPath, "", "install", "birdnet", "--plan", "--json")
	if code != 0 {
		t.Fatalf("birdnet --plan --json failed (code=%d): stderr=%q", code, errStr)
	}
	var got cliPlanOutput
	if err := json.Unmarshal([]byte(planOut), &got); err != nil {
		t.Fatalf("unmarshal plan: %v\n%s", err, planOut)
	}
	foundGPUCap := false
	for _, capStr := range got.Capabilities {
		if strings.Contains(capStr, "/dev/dri") {
			foundGPUCap = true
		}
	}
	if !foundGPUCap {
		t.Fatalf("expected GPU host capability in plan, got %v", got.Capabilities)
	}

	// 2. Non-TTY default install sends gpu=true and requires --allow-capabilities (or -y).
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "birdnet")
	if code == 0 || !strings.Contains(errStr, "/dev/dri") {
		t.Fatalf("expected GPU capability gate error, got code=%d stderr=%q", code, errStr)
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "birdnet", "--name", "birdnet-on", "-y")
	if code != 0 {
		t.Fatalf("birdnet -y failed (code=%d): stderr=%q", code, errStr)
	}
	body := rec.lastInstallMap(t)
	if gpuVal, ok := body["gpu"].(bool); !ok || !gpuVal {
		t.Fatalf("default birdnet install gpu = %#v, want true", body["gpu"])
	}

	// 3. --gpu=false disables GPU cleanly without needing capability acknowledgement.
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "birdnet", "--name", "birdnet-off", "--gpu=false")
	if code != 0 {
		t.Fatalf("birdnet --gpu=false failed (code=%d): stderr=%q", code, errStr)
	}
	body = rec.lastInstallMap(t)
	if gpuVal, ok := body["gpu"].(bool); !ok || gpuVal {
		t.Fatalf("birdnet --gpu=false gpu = %#v, want false", body["gpu"])
	}

	// 4. --gpu=false on required-GPU app returns a clear CLI error.
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "frigate", "--gpu=false")
	if code == 0 || !strings.Contains(errStr, "requires a host GPU") {
		t.Fatalf("expected required GPU error, got code=%d stderr=%q", code, errStr)
	}

	// 5. --gpu=true on app without GPU support returns a clear CLI error.
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "plain", "--gpu=true")
	if code == 0 || !strings.Contains(errStr, "does not declare GPU support") {
		t.Fatalf("expected unsupported GPU error, got code=%d stderr=%q", code, errStr)
	}

	// 6. --gpu=true when host GPU vendor mismatches returns a clear CLI error.
	detectGPUFn = func() doctor.GPUInfo {
		return doctor.GPUInfo{
			Available: true,
			Hardware:  true,
			Vendor:    "AMD",
			Devices:   []string{"/dev/dri/renderD128"},
			GIDs:      []int{44},
		}
	}
	code, _, errStr = runCLIWithSocket(t, sockPath, "", "install", "birdnet", "--gpu=true")
	if code == 0 || !strings.Contains(errStr, "intel") {
		t.Fatalf("expected vendor mismatch error for --gpu=true, got code=%d stderr=%q", code, errStr)
	}
}
