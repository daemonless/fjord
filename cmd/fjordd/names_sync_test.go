package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/stack"
)

type probeMockProxy struct {
	srv       *httptest.Server
	mu        sync.Mutex
	hosts     []providerHost
	updated   []providerHost
	probed    []string
	reach     map[string]bool
	probeResp map[string]probeResult
	onProbe   func(target string, call int) (probeResult, bool)
}

func newProbeMockProxy(t *testing.T, reach map[string]bool) *probeMockProxy {
	t.Helper()
	m := &probeMockProxy{reach: reach}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"setup":     map[string]any{"complete": true},
			"domain":    "apps.test",
			"proxyName": "example.com",
			"trustUrl":  "http://example.com/trust",
		})
	})
	mux.HandleFunc("/api/v1/trust", func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256(m.srv.Certificate().Raw)
		json.NewEncoder(w).Encode(map[string]any{
			"needed":      true,
			"rootUrl":     "/trust/root.crt",
			"fingerprint": strings.ToUpper(hex.EncodeToString(sum[:])),
		})
	})
	mux.HandleFunc("/trust/root.crt", func(w http.ResponseWriter, r *http.Request) {
		pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: m.srv.Certificate().Raw})
	})
	mux.HandleFunc("/api/v1/probe", func(w http.ResponseWriter, r *http.Request) {
		addr := r.URL.Query().Get("address")
		port := r.URL.Query().Get("port")
		target := addr + ":" + port
		m.mu.Lock()
		m.probed = append(m.probed, target)
		callNum := len(m.probed)
		fn := m.onProbe
		custom, hasCustom := m.probeResp[target]
		ok := m.reach[target]
		m.mu.Unlock()
		if fn != nil {
			if pr, handled := fn(target, callNum); handled {
				json.NewEncoder(w).Encode(pr)
				return
			}
		}
		if hasCustom {
			json.NewEncoder(w).Encode(custom)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"reachable": ok, "https": false})
	})
	mux.HandleFunc("/api/v1/hosts", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if r.Method == http.MethodPost {
			var in struct {
				Name   string `json:"name"`
				Ref    string `json:"ref"`
				Access string `json:"access"`
				Target struct {
					Address         string `json:"address"`
					Port            int    `json:"port"`
					HTTPS           bool   `json:"https"`
					AcceptUntrusted bool   `json:"acceptUntrusted"`
				} `json:"target"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			var h providerHost
			h.ID = "h-" + in.Name
			h.Name = in.Name
			h.URL = "https://" + in.Name + ".apps.test/"
			h.Ref = in.Ref
			h.Access = in.Access
			h.Target = in.Target
			m.hosts = append(m.hosts, h)
			json.NewEncoder(w).Encode(h)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"hosts": m.hosts})
	})
	mux.HandleFunc("/api/v1/hosts/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Name   string `json:"name"`
			Ref    string `json:"ref"`
			Access string `json:"access"`
			Target struct {
				Address         string `json:"address"`
				Port            int    `json:"port"`
				HTTPS           bool   `json:"https"`
				AcceptUntrusted bool   `json:"acceptUntrusted"`
			} `json:"target"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/hosts/")
		m.mu.Lock()
		defer m.mu.Unlock()
		for i := range m.hosts {
			if m.hosts[i].ID == id {
				m.hosts[i].Name = in.Name
				m.hosts[i].Target = in.Target
				m.hosts[i].Access = in.Access
				m.hosts[i].Ref = in.Ref
				m.updated = append(m.updated, m.hosts[i])
				json.NewEncoder(w).Encode(m.hosts[i])
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	m.srv = httptest.NewUnstartedServer(mux)
	m.srv.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t, "example.com")}}
	m.srv.StartTLS()
	t.Cleanup(m.srv.Close)
	return m
}

func (m *probeMockProxy) provider(t *testing.T) *provider {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(m.srv.Certificate())
	return &provider{
		Stack:       "rp",
		base:        m.srv.URL,
		key:         "k",
		pin:         &providerPin{TrustName: "example.com"},
		publicRoots: pool,
	}
}

func useTestHostIPv4s(t *testing.T, ips ...string) {
	t.Helper()
	prev := hostIPv4sFn
	hostIPv4sFn = func() []string { return append([]string(nil), ips...) }
	t.Cleanup(func() { hostIPv4sFn = prev })
}

func useTestLANNetwork(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	conf := `{"cniVersion":"0.4.0","name":"lan","plugins":[{"type":"epair","bridge":"bridge0","ipam":{"type":"dhcp"}}]}`
	if err := os.WriteFile(filepath.Join(dir, "lan.conflist"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hostnet.UseConflists(dir))
}

func TestSyncTargetsFullNetworkLifecycle(t *testing.T) {
	useTestLANNetwork(t)
	useTestHostIPv4s(t, "192.168.86.212")
	reach := map[string]bool{
		"192.168.86.212:3180": true,
		"192.168.86.212:3000": true,
	}
	m := newProbeMockProxy(t, reach)
	var h providerHost
	h.ID, h.Name, h.Access, h.Ref = "h1", "speed", "home", nameRef("t-pod")
	h.Target.Address, h.Target.Port = "192.168.86.212", 3180
	m.hosts = []providerHost{h}
	p := m.provider(t)
	ctx := context.Background()

	bridgeCompose := "services:\n  openspeedtest:\n    image: openspeedtest:latest\n    ports:\n      - \"3180:3000\"\nx-fjord:\n  web_port: \"3180\"\n"
	lanCompose := "services:\n  openspeedtest:\n    image: openspeedtest:latest\n    x-fjord-published:\n      - \"3180:3000\"\n    networks:\n      lan:\n        ipv4_address: 192.168.86.235\nnetworks:\n  lan:\n    external: true\nx-fjord:\n  web_port: \"3180\"\n"
	lanDHCPCompose := "services:\n  openspeedtest:\n    image: openspeedtest:latest\n    x-fjord-published:\n      - \"3180:3000\"\n    networks:\n      lan:\nnetworks:\n  lan:\n    external: true\nx-fjord:\n  web_port: \"3180\"\n"
	hostCompose := "services:\n  openspeedtest:\n    image: openspeedtest:latest\n    network_mode: host\n    x-fjord-published:\n      - \"3180:3000\"\nx-fjord:\n  web_port: \"3180\"\n"

	// 1. bridge (192.168.86.212:3180) -> LAN static (192.168.86.235:3000)
	st := &stack.Stack{Name: "t-pod", Compose: lanCompose}
	status := engine.StackStatus{State: "running", Containers: []engine.ContainerStatus{
		{Name: "t-pod-openspeedtest-1", Service: "openspeedtest", State: "running", Addresses: map[string]string{"lan": "192.168.86.235"}},
	}}
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("bridge->LAN static: %v", err)
	}
	if m.hosts[0].Target.Address != "192.168.86.235" || m.hosts[0].Target.Port != 3000 {
		t.Fatalf("bridge->LAN static target = %s:%d, want 192.168.86.235:3000", m.hosts[0].Target.Address, m.hosts[0].Target.Port)
	}

	// 2. LAN static (192.168.86.235:3000) -> LAN DHCP (192.168.86.163:3000)
	st.Compose = lanDHCPCompose
	status.Containers[0].Addresses = map[string]string{"lan": "192.168.86.163"}
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("LAN static->LAN DHCP: %v", err)
	}
	if m.hosts[0].Target.Address != "192.168.86.163" || m.hosts[0].Target.Port != 3000 {
		t.Fatalf("LAN static->LAN DHCP target = %s:%d, want 192.168.86.163:3000", m.hosts[0].Target.Address, m.hosts[0].Target.Port)
	}

	// 3. LAN DHCP (192.168.86.163:3000) -> host (192.168.86.212:3000)
	st.Compose = hostCompose
	status.Containers[0].Addresses = nil
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("LAN DHCP->host: %v", err)
	}
	if m.hosts[0].Target.Address != "192.168.86.212" || m.hosts[0].Target.Port != 3000 {
		t.Fatalf("LAN DHCP->host target = %s:%d, want 192.168.86.212:3000", m.hosts[0].Target.Address, m.hosts[0].Target.Port)
	}

	// 4. host (192.168.86.212:3000) -> bridge (192.168.86.212:3180) via fast path (no probe)
	probedBefore := len(m.probed)
	st.Compose = bridgeCompose
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("host->bridge: %v", err)
	}
	if m.hosts[0].Target.Address != "192.168.86.212" || m.hosts[0].Target.Port != 3180 {
		t.Fatalf("host->bridge target = %s:%d, want 192.168.86.212:3180", m.hosts[0].Target.Address, m.hosts[0].Target.Port)
	}
	if len(m.probed) != probedBefore {
		t.Fatalf("host->bridge should reuse ownHostIP without probing; probed=%v", m.probed[probedBefore:])
	}
}

func TestSyncTargetsMultiServiceNamedApp(t *testing.T) {
	useTestLANNetwork(t)
	useTestHostIPv4s(t, "192.168.86.212")
	m := newProbeMockProxy(t, map[string]bool{"192.168.86.212:8100": true, "192.168.86.212:3000": true})
	var h providerHost
	h.ID, h.Name, h.Access, h.Ref = "h1", "photocraft", "home", nameRef("apps/photocraft")
	h.Target.Address, h.Target.Port = "192.168.86.212", 8100
	m.hosts = []providerHost{h}
	p := m.provider(t)
	ctx := context.Background()

	lanSt := &stack.Stack{
		Name:    "apps",
		Compose: "services:\n  photocraft:\n    image: x\n    x-fjord-published:\n      - \"8100:3000\"\n    networks:\n      lan:\nnetworks:\n  lan:\n    external: true\n",
	}
	status := engine.StackStatus{State: "running", Containers: []engine.ContainerStatus{
		{Name: "apps-photocraft-1", Service: "photocraft", State: "running", Addresses: map[string]string{"lan": "192.168.86.240"}},
	}}
	if err := p.syncStack(ctx, lanSt, status); err != nil {
		t.Fatalf("svc bridge->LAN: %v", err)
	}
	if m.hosts[0].Target.Address != "192.168.86.240" || m.hosts[0].Target.Port != 3000 {
		t.Fatalf("svc bridge->LAN target = %s:%d, want 192.168.86.240:3000", m.hosts[0].Target.Address, m.hosts[0].Target.Port)
	}

	bridgeSt := &stack.Stack{
		Name:    "apps",
		Compose: "services:\n  photocraft:\n    image: x\n    ports:\n      - \"8100:3000\"\n",
	}
	status.Containers[0].Addresses = nil
	if err := p.syncStack(ctx, bridgeSt, status); err != nil {
		t.Fatalf("svc LAN->bridge: %v", err)
	}
	if m.hosts[0].Target.Address != "192.168.86.212" || m.hosts[0].Target.Port != 8100 {
		t.Fatalf("svc LAN->bridge target = %s:%d, want 192.168.86.212:8100", m.hosts[0].Target.Address, m.hosts[0].Target.Port)
	}
}

type staticStatusBackend struct {
	engine.Backend
	status engine.StackStatus
}

func (b staticStatusBackend) Status(context.Context, *stack.Stack) (engine.StackStatus, error) {
	return b.status, nil
}

func TestSameHostProxyAppJailBridgeFallback(t *testing.T) {
	useTestLANNetwork(t)
	useTestHostIPv4s(t, "192.168.86.212")
	reach := map[string]bool{
		"192.168.86.212:3181": false,
		"10.0.0.2:3000":       true,
		"10.0.0.3:3000":       true,
	}
	m := newProbeMockProxy(t, reach)
	p := m.provider(t)
	ctx := context.Background()

	director := "options:\n  - virtualnet: ':<random> default'\n  - nat:\nservices:\n  openspeedtest:\n    name: t_aj_openspeedtest\n    options:\n      - expose: '3181:3000 proto:tcp'\n"
	compose := "services:\n  openspeedtest:\n    image: openspeedtest:latest\n    ports:\n      - \"3181:3000\"\nx-fjord:\n  web_port: \"3181\"\n"
	st := &stack.Stack{
		Name:     "t-aj",
		Compose:  compose,
		Director: director,
		State:    &stack.State{SchemaVersion: 1, Engine: "appjail", DesiredState: "running"},
	}
	status := engine.StackStatus{
		State: "running",
		Containers: []engine.ContainerStatus{
			{Name: "t_aj_openspeedtest", Service: "openspeedtest", State: "running", Address: "10.0.0.2"},
		},
	}

	// 1. p.name via installNameRequest: probes 192.168.86.212:3181 (fails), succeeds on 10.0.0.2:3000.
	nreq, ok := installNameRequest(st, status, "speedaj", "http://192.168.86.212:3567", ownAddress)
	if !ok {
		t.Fatal("installNameRequest returned false")
	}
	res := p.name(ctx, nreq)
	if res.Host == nil {
		t.Fatalf("p.name failed: %s", res.Error)
	}
	if res.Host.Target.Address != "10.0.0.2" || res.Host.Target.Port != 3000 {
		t.Fatalf("p.name target = %s:%d, want 10.0.0.2:3000", res.Host.Target.Address, res.Host.Target.Port)
	}
	if !slices.Equal(m.probed, []string{"192.168.86.212:3181", "10.0.0.2:3000"}) {
		t.Fatalf("probe order = %v, want [192.168.86.212:3181 10.0.0.2:3000]", m.probed)
	}

	// 2. syncStack when already at 10.0.0.2:3000 does not probe or churn.
	m.probed = nil
	m.updated = nil
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("syncStack steady: %v", err)
	}
	if len(m.probed) != 0 || len(m.updated) != 0 {
		t.Fatalf("steady AppJail bridge should not probe or update: probed=%v updated=%v", m.probed, m.updated)
	}

	// 3. Move AppJail stack to LAN (192.168.86.235) -> syncStack switches to 192.168.86.235:3000.
	st.Director = "services:\n  openspeedtest:\n    name: t_aj_openspeedtest\n    options:\n      - bridge: 'epair:openspeedtest bridge:bridge0'\n      - ifconfig: 'sb_openspeedtest:192.168.86.235/24'\n"
	st.Compose = "services:\n  openspeedtest:\n    image: openspeedtest:latest\n    x-fjord-published:\n      - \"3181:3000\"\n    networks:\n      lan:\n        ipv4_address: 192.168.86.235\nnetworks:\n  lan:\n    external: true\nx-fjord:\n  web_port: \"3181\"\n"
	status.Containers[0].Address = "192.168.86.235"
	status.Containers[0].Addresses = map[string]string{"lan": "192.168.86.235"}
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("syncStack AppJail LAN: %v", err)
	}
	if m.hosts[0].Target.Address != "192.168.86.235" || m.hosts[0].Target.Port != 3000 {
		t.Fatalf("AppJail LAN target = %s:%d, want 192.168.86.235:3000", m.hosts[0].Target.Address, m.hosts[0].Target.Port)
	}

	// 4. Move back to AppJail bridge (10.0.0.3:3000) -> probes 192.168.86.212:3181 then falls back to 10.0.0.3:3000.
	m.probed = nil
	st.Director = director
	st.Compose = compose
	status.Containers[0].Address = "10.0.0.3"
	status.Containers[0].Addresses = nil
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("syncStack back to AppJail bridge: %v", err)
	}
	if m.hosts[0].Target.Address != "10.0.0.3" || m.hosts[0].Target.Port != 3000 {
		t.Fatalf("back to AppJail bridge target = %s:%d, want 10.0.0.3:3000", m.hosts[0].Target.Address, m.hosts[0].Target.Port)
	}
	if !slices.Equal(m.probed, []string{"192.168.86.212:3181", "10.0.0.3:3000"}) {
		t.Fatalf("back-to-bridge probe order = %v", m.probed)
	}

	// 5. Manual pairing via addNames populates AppJail bridge fallback too.
	root := t.TempDir()
	ensureInstance(root)
	instanceID = loadSettings(root).Instance.ID
	if err := saveNamesLinkKey(root, "k"); err != nil {
		t.Fatal(err)
	}
	settings := loadSettings(root)
	settings.NamesLink = &NamesLink{URL: m.srv.URL, ProxyName: "example.com"}
	if err := saveSettings(root, settings); err != nil {
		t.Fatal(err)
	}
	srv := &server{
		manager:   stack.NewManager(filepath.Join(root, "stacks")),
		fjordRoot: root,
		backends:  map[string]engine.Backend{"appjail": staticStatusBackend{Backend: engine.Unavailable("appjail"), status: status}},
	}
	if lp, err := srv.findProvider(ctx); err != nil || lp == nil {
		t.Fatalf("findProvider: %v", err)
	} else if _, _, err := lp.status(ctx); err != nil {
		t.Fatalf("pin: %v", err)
	}
	if err := srv.manager.Save(&stack.Stack{Name: "t-aj", Compose: compose, Director: director}); err != nil {
		t.Fatal(err)
	}
	if err := srv.manager.SaveState("t-aj", st.State); err != nil {
		t.Fatal(err)
	}
	m.hosts = nil
	m.probed = nil
	req := httptest.NewRequest(http.MethodPost, "/api/names", strings.NewReader(`{"names":[{"stack":"t-aj","label":"speedaj","address":"192.168.86.212","port":3181}]}`))
	rec := httptest.NewRecorder()
	srv.addNames(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("addNames HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Results []nameResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Results) != 1 || out.Results[0].Host == nil {
		t.Fatalf("addNames result = %s err=%v", rec.Body.String(), err)
	}
	if got := out.Results[0].Host.Target; got.Address != "10.0.0.3" || got.Port != 3000 {
		t.Fatalf("addNames target = %s:%d, want 10.0.0.3:3000", got.Address, got.Port)
	}
}

type fakeAppJailInstallBackend struct {
	engine.Backend
	privDeleted []string
}

func (b *fakeAppJailInstallBackend) Capabilities() engine.Capabilities {
	return engine.Capabilities{DirectorBundles: true, RestartPolicies: []string{"no", "always"}}
}

func (b *fakeAppJailInstallBackend) Networks(context.Context) ([]engine.Network, error) {
	return nil, nil
}

func (b *fakeAppJailInstallBackend) DeleteNetwork(_ context.Context, name string) error {
	b.privDeleted = append(b.privDeleted, name)
	return nil
}

func (b *fakeAppJailInstallBackend) Preflight(context.Context, *stack.Stack) ([]string, error) {
	return nil, nil
}

func (b *fakeAppJailInstallBackend) Up(context.Context, *stack.Stack) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("up ok\n")), nil
}

func (b *fakeAppJailInstallBackend) Status(context.Context, *stack.Stack) (engine.StackStatus, error) {
	return engine.StackStatus{State: "running"}, nil
}

func TestInstallNetworkPlanWithModesKeepsAppjailExpose(t *testing.T) {
	declared := map[string]string{"gitea": "default", "*": "private"}
	if got := installNetworkPlan(installRequest{NetworkModes: map[string]string{"gitea": "bridge", "postgres": "bridge"}}, declared); got != nil {
		t.Fatalf("NetworkModes set: installNetworkPlan = %v, want nil", got)
	}

	root := t.TempDir()
	ensureInstance(root)
	be := &fakeAppJailInstallBackend{Backend: engine.Unavailable("appjail")}
	srv := &server{
		manager:     stack.NewManager(filepath.Join(root, "stacks")),
		fjordRoot:   root,
		cat:         catalog.New(t.TempDir(), nil),
		hist:        history.New(root),
		backends:    map[string]engine.Backend{"appjail": be},
		defEngine:   "appjail",
		platformsFn: builtHere,
	}

	manifestYAML := `services:
  gitea:
    image: ghcr.io/daemonless/gitea:latest
    ports:
      - "${WEB_PORT}:3000"
  postgres:
    image: ghcr.io/daemonless/postgres:latest
x-fjord:
  web_port: "${WEB_PORT}"
  networking:
    gitea: default
    "*": private
  variables:
    - name: WEB_PORT
      type: port
      default: "3000"
  appjail:
    director: |
      options:
        - virtualnet: ':<random> default'
        - nat:
      services:
        gitea:
          name: gitea
          options:
            - expose: '${WEB_PORT}:3000 proto:tcp'
        postgres:
          name: postgres
    makejail: |
      INCLUDE ghcr.io/daemonless/base
    env_defaults: |
      WEB_PORT=3000
`
	body, _ := json.Marshal(installRequest{
		Name:         "gitea-aj",
		AppID:        "gitea",
		Manifest:     manifestYAML,
		Engine:       "appjail",
		Values:       map[string]string{"WEB_PORT": "3190"},
		NetworkModes: map[string]string{"gitea": "bridge", "postgres": "bridge"},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/apps/install", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.handleInstall(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleInstall HTTP %d: %s", rec.Code, rec.Body.String())
	}
	id := rec.Header().Get("X-Fjord-Stack-Id")
	if id == "" {
		t.Fatalf("missing X-Fjord-Stack-Id header; body=%s", rec.Body.String())
	}
	st, err := srv.manager.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	if !strings.Contains(st.Director, "expose:") || !strings.Contains(st.Director, ":3000 proto:tcp") {
		t.Fatalf("expected expose rule preserved in appjail-director.yml, got:\n%s", st.Director)
	}
	if strings.Contains(st.Director, "_priv") {
		t.Fatalf("unexpected private network attached in bridge install:\n%s", st.Director)
	}
	if port := strconv.Itoa(3190); !strings.Contains(st.Env, port) {
		t.Fatalf("expected WEB_PORT=3190 in .env, got:\n%s", st.Env)
	}
}

func TestSyncStackPreservesHostnameAndExternalTarget(t *testing.T) {
	useTestLANNetwork(t)
	useTestHostIPv4s(t, "192.168.86.212")
	m := newProbeMockProxy(t, map[string]bool{
		"192.168.86.212:3000": true,
	})
	var hostEntry, extEntry providerHost
	hostEntry.ID, hostEntry.Name, hostEntry.Access, hostEntry.Ref = "h1", "speed-host", "home", nameRef("t-host")
	hostEntry.Target.Address, hostEntry.Target.Port = "nas.local", 3180
	extEntry.ID, extEntry.Name, extEntry.Access, extEntry.Ref = "h2", "speed-ext", "home", nameRef("t-ext")
	extEntry.Target.Address, extEntry.Target.Port = "198.51.100.9", 3180
	m.hosts = []providerHost{hostEntry, extEntry}
	p := m.provider(t)
	ctx := context.Background()

	hostSt := &stack.Stack{
		Name:    "t-host",
		Compose: "services:\n  openspeedtest:\n    image: openspeedtest:latest\n    network_mode: host\n    x-fjord-published:\n      - \"3180:3000\"\nx-fjord:\n  web_port: \"3180\"\n",
	}
	status := engine.StackStatus{
		State:      "running",
		Containers: []engine.ContainerStatus{{Name: "t-host-openspeedtest-1", Service: "openspeedtest", State: "running"}},
	}
	if err := p.syncStack(ctx, hostSt, status); err != nil {
		t.Fatalf("syncStack hostname target: %v", err)
	}
	if m.hosts[0].Target.Address != "nas.local" || m.hosts[0].Target.Port != 3000 {
		t.Fatalf("hostname target = %s:%d, want nas.local:3000", m.hosts[0].Target.Address, m.hosts[0].Target.Port)
	}
	if len(m.probed) != 0 {
		t.Fatalf("hostname target should not probe; probed=%v", m.probed)
	}

	extSt := &stack.Stack{
		Name:    "t-ext",
		Compose: hostSt.Compose,
	}
	status.Containers[0].Name = "t-ext-openspeedtest-1"
	if err := p.syncStack(ctx, extSt, status); err != nil {
		t.Fatalf("syncStack external IP target: %v", err)
	}
	if m.hosts[1].Target.Address != "198.51.100.9" || m.hosts[1].Target.Port != 3000 {
		t.Fatalf("external target = %s:%d, want 198.51.100.9:3000", m.hosts[1].Target.Address, m.hosts[1].Target.Port)
	}
	if len(m.probed) != 0 {
		t.Fatalf("external target should not probe; probed=%v", m.probed)
	}
}

type dynamicStatusBackend struct {
	engine.Backend
	mu     sync.Mutex
	status engine.StackStatus
}

func (b *dynamicStatusBackend) setStatus(s engine.StackStatus) {
	b.mu.Lock()
	b.status = s
	b.mu.Unlock()
}

func (b *dynamicStatusBackend) Status(context.Context, *stack.Stack) (engine.StackStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status, nil
}

func TestSyncTargetsMidFlightAndRetryRefresh(t *testing.T) {
	useTestLANNetwork(t)
	useTestHostIPv4s(t, "192.168.86.212")

	prevDelays := syncTargetRetryDelays
	syncTargetRetryDelays = []time.Duration{10 * time.Millisecond}
	t.Cleanup(func() { syncTargetRetryDelays = prevDelays })

	root := t.TempDir()
	ensureInstance(root)
	instanceID = loadSettings(root).Instance.ID

	var hostsGateMu sync.Mutex
	var firstHostsStarted chan struct{}
	var releaseFirstHosts chan struct{}
	var proxyBase string

	var hostsMu sync.Mutex
	hosts := []providerHost{{
		ID:     "h1",
		Name:   "speed",
		Access: "home",
		Ref:    nameRef("t-dhcp"),
	}}
	hosts[0].Target.Address = "192.168.86.212"
	hosts[0].Target.Port = 3180

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"setup":     map[string]any{"complete": true},
			"domain":    "apps.test",
			"proxyName": "example.com",
			"trustUrl":  "http://example.com/trust",
		})
	})
	mux.HandleFunc("/api/v1/trust", func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256(srv.Certificate().Raw)
		json.NewEncoder(w).Encode(map[string]any{
			"needed":      true,
			"rootUrl":     "/trust/root.crt",
			"fingerprint": strings.ToUpper(hex.EncodeToString(sum[:])),
		})
	})
	mux.HandleFunc("/trust/root.crt", func(w http.ResponseWriter, r *http.Request) {
		pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	})
	mux.HandleFunc("/api/v1/probe", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"reachable": false})
	})
	mux.HandleFunc("/api/v1/hosts", func(w http.ResponseWriter, r *http.Request) {
		hostsGateMu.Lock()
		started := firstHostsStarted
		release := releaseFirstHosts
		firstHostsStarted = nil
		releaseFirstHosts = nil
		hostsGateMu.Unlock()
		if started != nil {
			close(started)
			<-release
		}
		hostsMu.Lock()
		defer hostsMu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"hosts": hosts})
	})
	mux.HandleFunc("/api/v1/hosts/", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name   string `json:"name"`
			Ref    string `json:"ref"`
			Access string `json:"access"`
			Target struct {
				Address         string `json:"address"`
				Port            int    `json:"port"`
				HTTPS           bool   `json:"https"`
				AcceptUntrusted bool   `json:"acceptUntrusted"`
			} `json:"target"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/hosts/")
		hostsMu.Lock()
		defer hostsMu.Unlock()
		for i := range hosts {
			if hosts[i].ID == id {
				hosts[i].Target = in.Target
				json.NewEncoder(w).Encode(hosts[i])
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	srv = httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t, "example.com")}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	proxyBase = srv.URL

	if err := saveNamesLinkKey(root, "k"); err != nil {
		t.Fatal(err)
	}
	settings := loadSettings(root)
	settings.NamesLink = &NamesLink{URL: proxyBase, ProxyName: "example.com"}
	if err := saveSettings(root, settings); err != nil {
		t.Fatal(err)
	}

	compose := "services:\n  openspeedtest:\n    image: openspeedtest:latest\n    x-fjord-published:\n      - \"3180:3000\"\n    networks:\n      lan:\nnetworks:\n  lan:\n    external: true\nx-fjord:\n  web_port: \"3180\"\n"
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	if err := mgr.Save(&stack.Stack{Name: "t-dhcp", Compose: compose}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("t-dhcp", &stack.State{SchemaVersion: 1, Engine: "podman", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}
	initialStatus := engine.StackStatus{
		State:      "running",
		Containers: []engine.ContainerStatus{{Name: "t-dhcp-openspeedtest-1", Service: "openspeedtest", State: "running"}},
	}
	leaseStatus := engine.StackStatus{
		State: "running",
		Containers: []engine.ContainerStatus{{
			Name:      "t-dhcp-openspeedtest-1",
			Service:   "openspeedtest",
			State:     "running",
			Addresses: map[string]string{"lan": "192.168.86.177"},
		}},
	}
	be := &dynamicStatusBackend{Backend: engine.Unavailable("podman"), status: initialStatus}
	s := &server{
		manager:   mgr,
		fjordRoot: root,
		backends:  map[string]engine.Backend{"podman": be},
		defEngine: "podman",
	}
	// Pin the proxy cert so syncTargets does not need an interactive trust step.
	if lp, err := s.findProvider(context.Background()); err != nil || lp == nil {
		t.Fatalf("findProvider: %v", err)
	} else if _, _, err := lp.status(context.Background()); err != nil {
		t.Fatalf("pin: %v", err)
	}

	st, err := mgr.Get("t-dhcp")
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Mid-flight syncTargets call while pass 1 is in progress sets
	// pendingSync and runs a fresh pass that picks up the new DHCP lease.
	hostsGateMu.Lock()
	firstHostsStarted = make(chan struct{})
	releaseFirstHosts = make(chan struct{})
	startedCh := firstHostsStarted
	releaseCh := releaseFirstHosts
	hostsGateMu.Unlock()

	s.syncTargets(st, initialStatus)
	<-startedCh
	be.setStatus(leaseStatus)
	s.syncTargets(st, leaseStatus) // arrives while first sync is in flight
	close(releaseCh)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hostsMu.Lock()
		addr, port := hosts[0].Target.Address, hosts[0].Target.Port
		hostsMu.Unlock()
		if addr == "192.168.86.177" && port == 3000 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	hostsMu.Lock()
	gotAddr, gotPort := hosts[0].Target.Address, hosts[0].Target.Port
	hostsMu.Unlock()
	if gotAddr != "192.168.86.177" || gotPort != 3000 {
		t.Fatalf("after mid-flight DHCP lease: target = %s:%d, want 192.168.86.177:3000", gotAddr, gotPort)
	}

	// Wait for syncing flag to drain before Case 2.
	drainDeadline := time.Now().Add(time.Second)
	for time.Now().Before(drainDeadline) {
		s.syncMu.Lock()
		busy := s.syncing["t-dhcp"]
		s.syncMu.Unlock()
		if !busy {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Case 2: Retry refresh (try > 0) reloads fresh status when try == 0 failed
	// with "cannot reach" (while the previous LAN IP was unreachable and before
	// the new DHCP lease landed).
	hostsMu.Lock()
	hosts[0].Target.Address = "192.168.86.177"
	hosts[0].Target.Port = 3000
	hostsMu.Unlock()
	secondLease := engine.StackStatus{
		State: "running",
		Containers: []engine.ContainerStatus{{
			Name:      "t-dhcp-openspeedtest-1",
			Service:   "openspeedtest",
			State:     "running",
			Addresses: map[string]string{"lan": "192.168.86.188"},
		}},
	}
	be.setStatus(secondLease)
	s.syncTargets(st, initialStatus) // try 0 sees initialStatus ("cannot reach"), try 1 refreshes from Status()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hostsMu.Lock()
		addr, port := hosts[0].Target.Address, hosts[0].Target.Port
		hostsMu.Unlock()
		if addr == "192.168.86.188" && port == 3000 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	hostsMu.Lock()
	gotAddr, gotPort = hosts[0].Target.Address, hosts[0].Target.Port
	hostsMu.Unlock()
	if gotAddr != "192.168.86.188" || gotPort != 3000 {
		t.Fatalf("after retry refresh: target = %s:%d, want 192.168.86.188:3000", gotAddr, gotPort)
	}
}

func TestSyncStackReprobesTLSOnLANAddressChange(t *testing.T) {
	useTestLANNetwork(t)
	useTestHostIPv4s(t, "198.51.100.10")
	m := newProbeMockProxy(t, map[string]bool{
		"198.51.100.55:8080": true,
	})
	m.probeResp = map[string]probeResult{
		"198.51.100.55:8080": {Reachable: true, HTTPS: false, UntrustedCert: false},
		"198.51.100.66:8443": {Reachable: true, HTTPS: true, UntrustedCert: true},
	}

	var h providerHost
	h.ID, h.Name, h.Access, h.Ref = "h1", "app", "home", nameRef("t-lan-reprobe")
	// Old colliding target had stale HTTPS=true, AcceptUntrusted=true.
	h.Target.Address, h.Target.Port = "198.51.100.2", 8080
	h.Target.HTTPS, h.Target.AcceptUntrusted = true, true
	m.hosts = []providerHost{h}
	p := m.provider(t)
	ctx := context.Background()

	st := &stack.Stack{
		Name:    "t-lan-reprobe",
		Compose: "services:\n  web:\n    image: app:latest\n    x-fjord-published:\n      - \"8080:8080\"\n    networks:\n      lan:\n        ipv4_address: 198.51.100.55\nnetworks:\n  lan:\n    external: true\nx-fjord:\n  web_port: \"8080\"\n",
	}
	status := engine.StackStatus{
		State: "running",
		Containers: []engine.ContainerStatus{
			{Name: "t-lan-reprobe-web-1", Service: "web", State: "running", Addresses: map[string]string{"lan": "198.51.100.55"}},
		},
	}
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("syncStack to plain HTTP LAN IP: %v", err)
	}
	got := m.hosts[0].Target
	if got.Address != "198.51.100.55" || got.Port != 8080 || got.HTTPS || got.AcceptUntrusted {
		t.Fatalf("after move to plain HTTP LAN IP: target = %+v, want 198.51.100.55:8080 https=false acceptUntrusted=false", got)
	}

	// Steady state at the same LAN IP and port does not re-probe.
	m.probed = nil
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("syncStack steady: %v", err)
	}
	if len(m.probed) != 0 {
		t.Fatalf("expected zero probes when LAN target unchanged, got %v", m.probed)
	}

	// Moving to a self-signed TLS LAN target updates HTTPS and AcceptUntrusted to true.
	st.Compose = "services:\n  web:\n    image: app:latest\n    x-fjord-published:\n      - \"8443:8443\"\n    networks:\n      lan:\n        ipv4_address: 198.51.100.66\nnetworks:\n  lan:\n    external: true\nx-fjord:\n  web_port: \"8443\"\n"
	status.Containers[0].Addresses = map[string]string{"lan": "198.51.100.66"}
	if err := p.syncStack(ctx, st, status); err != nil {
		t.Fatalf("syncStack to HTTPS LAN IP: %v", err)
	}
	got = m.hosts[0].Target
	if got.Address != "198.51.100.66" || got.Port != 8443 || !got.HTTPS || !got.AcceptUntrusted {
		t.Fatalf("after move to HTTPS LAN IP: target = %+v, want 198.51.100.66:8443 https=true acceptUntrusted=true", got)
	}
}

func TestSyncTargetsRetriesUntilNewLANIPReachableForTLSReprobe(t *testing.T) {
	useTestLANNetwork(t)
	useTestHostIPv4s(t, "198.51.100.10")

	prevDelays := syncTargetRetryDelays
	syncTargetRetryDelays = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	t.Cleanup(func() { syncTargetRetryDelays = prevDelays })

	m := newProbeMockProxy(t, nil)
	m.onProbe = func(target string, call int) (probeResult, bool) {
		if call == 1 {
			return probeResult{Reachable: false}, true
		}
		return probeResult{Reachable: true, HTTPS: false, UntrustedCert: false}, true
	}

	root := t.TempDir()
	ensureInstance(root)
	instanceID = loadSettings(root).Instance.ID
	if err := saveNamesLinkKey(root, "k"); err != nil {
		t.Fatal(err)
	}
	settings := loadSettings(root)
	settings.NamesLink = &NamesLink{URL: m.srv.URL, ProxyName: "example.com"}
	if err := saveSettings(root, settings); err != nil {
		t.Fatal(err)
	}

	var h providerHost
	h.ID, h.Name, h.Access, h.Ref = "h1", "app", "home", nameRef("t-lan-boot")
	h.Target.Address, h.Target.Port = "198.51.100.2", 8080
	h.Target.HTTPS, h.Target.AcceptUntrusted = true, true
	m.hosts = []providerHost{h}

	compose := "services:\n  web:\n    image: app:latest\n    x-fjord-published:\n      - \"8080:8080\"\n    networks:\n      lan:\n        ipv4_address: 198.51.100.77\nnetworks:\n  lan:\n    external: true\nx-fjord:\n  web_port: \"8080\"\n"
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	if err := mgr.Save(&stack.Stack{Name: "t-lan-boot", Compose: compose}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("t-lan-boot", &stack.State{SchemaVersion: 1, Engine: "podman", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}
	status := engine.StackStatus{
		State: "running",
		Containers: []engine.ContainerStatus{
			{Name: "t-lan-boot-web-1", Service: "web", State: "running", Addresses: map[string]string{"lan": "198.51.100.77"}},
		},
	}
	be := &dynamicStatusBackend{Backend: engine.Unavailable("podman"), status: status}
	s := &server{
		manager:   mgr,
		fjordRoot: root,
		backends:  map[string]engine.Backend{"podman": be},
		defEngine: "podman",
	}
	if lp, err := s.findProvider(context.Background()); err != nil || lp == nil {
		t.Fatalf("findProvider: %v", err)
	} else if _, _, err := lp.status(context.Background()); err != nil {
		t.Fatalf("pin: %v", err)
	}

	st, err := mgr.Get("t-lan-boot")
	if err != nil {
		t.Fatal(err)
	}
	s.syncTargets(st, status)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		got := m.hosts[0].Target
		m.mu.Unlock()
		if got.Address == "198.51.100.77" && !got.HTTPS && !got.AcceptUntrusted {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.mu.Lock()
	got := m.hosts[0].Target
	m.mu.Unlock()
	t.Fatalf("after retry re-probe: target = %+v, want 198.51.100.77:8080 https=false acceptUntrusted=false", got)
}
