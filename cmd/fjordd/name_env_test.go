package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestStackNames(t *testing.T) {
	hosts := []providerHost{
		{Name: "sabnzbd", URL: "https://sabnzbd.home.example.com/", Ref: nameRef("sabnzbd"), ExtraNames: []string{"sab"}},
		{Name: "radarr", URL: "https://radarr.home.example.com/", Ref: nameRef("radarr")},
		{Name: "sabnzbd", URL: "https://sabnzbd.home.example.com/", Ref: "made by hand"},
	}
	got := stackNames(hosts, "sabnzbd")
	want := []string{"sabnzbd.home.example.com", "sab.home.example.com"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if got := stackNames(hosts, "lidarr"); len(got) != 0 {
		t.Fatalf("no name: got %v", got)
	}
}

func TestFillNameEnv(t *testing.T) {
	hints := map[string]string{"HOST_ALLOWLIST": "{names}", "BASE_URL": "https://{name}"}
	got := fillNameEnv(hints, []string{"a.home.lan", "b.home.lan"}, nil)
	if got["HOST_ALLOWLIST"] != "a.home.lan,b.home.lan" || got["BASE_URL"] != "https://a.home.lan" {
		t.Fatalf("got %v", got)
	}
	// Names taken away: the variables empty, not left at the old names.
	if got := fillNameEnv(hints, nil, nil); got["HOST_ALLOWLIST"] != "" || got["BASE_URL"] != "https://" {
		t.Fatalf("no names: got %v", got)
	}
}

func TestFillNameEnvProxy(t *testing.T) {
	hints := map[string]string{"TRUSTED_PROXIES": "{proxy}"}
	if !wantsProxy(hints) || wantsProxy(map[string]string{"HOST_ALLOWLIST": "{names}"}) {
		t.Fatal("wantsProxy")
	}
	got := fillNameEnv(hints, []string{"ha.home.lan"}, []string{"10.89.0.0/24", "10.89.1.0/24"})
	if got["TRUSTED_PROXIES"] != "10.89.0.0/24,10.89.1.0/24" {
		t.Fatalf("got %v", got)
	}
}

// A linked provider's requests come from its host.
func TestProxySourcesLinked(t *testing.T) {
	s := &server{}
	got := s.proxySources(context.Background(), &provider{linked: true, base: "https://192.168.4.20:8443"})
	if !reflect.DeepEqual(got, []string{"192.168.4.20"}) {
		t.Fatalf("got %v", got)
	}
}

func TestSubnetOf(t *testing.T) {
	subs := []string{"", "192.168.86.0/24", "10.89.0.0/24"}
	if got := subnetOf("10.89.0.6", subs); got != "10.89.0.0/24" {
		t.Errorf("bridge address: %q", got)
	}
	if got := subnetOf("192.168.5.16", subs); got != "192.168.5.16" {
		t.Errorf("no subnet known: %q", got)
	}
}

func TestSetEnvValues(t *testing.T) {
	env := "PUID=1000\n# a comment\nHOST_ALLOWLIST=old.lan\n"
	got, changed := setEnvValues(env, map[string]string{"HOST_ALLOWLIST": "new.lan", "BASE_URL": "https://new.lan"})
	want := "PUID=1000\n# a comment\nHOST_ALLOWLIST=new.lan\nBASE_URL=https://new.lan\n"
	if !changed || got != want {
		t.Fatalf("got %q", got)
	}
	if _, changed := setEnvValues(want, map[string]string{"HOST_ALLOWLIST": "new.lan"}); changed {
		t.Fatal("same value: nothing changed")
	}
	if got, _ := setEnvValues("", map[string]string{"A": "1"}); got != "A=1\n" {
		t.Fatalf("empty env: got %q", got)
	}
}

func TestNameEnvHintsFromCompose(t *testing.T) {
	s := &server{}
	st := &stack.Stack{Compose: "services:\n  app:\n    image: x\nx-fjord:\n  web_port: \"8080\"\n  name_env:\n    HOST_ALLOWLIST: \"{names}\"\n    \"bad key\": \"{name}\"\n"}
	got := s.nameEnvHints(context.Background(), st)
	if !reflect.DeepEqual(got, map[string]string{"HOST_ALLOWLIST": "{names}"}) {
		t.Fatalf("got %v", got)
	}
	if got := s.nameEnvHints(context.Background(), &stack.Stack{Compose: "services: {}\n"}); got != nil {
		t.Fatalf("no hint, no catalog: got %v", got)
	}
}

type nameEnvInstallBackend struct {
	engine.Backend
	mu        sync.Mutex
	recreated []string
}

func (b *nameEnvInstallBackend) Capabilities() engine.Capabilities {
	return engine.Capabilities{PinServices: true, UpdateServices: true}
}

func (b *nameEnvInstallBackend) Status(context.Context, *stack.Stack) (engine.StackStatus, error) {
	return engine.StackStatus{State: "running"}, nil
}

func (b *nameEnvInstallBackend) Recreate(_ context.Context, _ *stack.Stack, svcs []string) (io.ReadCloser, error) {
	b.mu.Lock()
	b.recreated = append(b.recreated, svcs...)
	b.mu.Unlock()
	return io.NopCloser(strings.NewReader(engine.WatchStartPrefix + "sabnzbd stays up for 1m0s\n")), nil
}

func (b *nameEnvInstallBackend) recreatedServices() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.recreated)
}

type installTestProxy struct {
	srv   *httptest.Server
	mu    sync.Mutex
	hosts []providerHost
}

func setupLinkedProxyServer(t *testing.T) (*server, *installTestProxy) {
	t.Helper()
	root := t.TempDir()
	ensureInstance(root)
	instanceID = loadSettings(root).Instance.ID

	fp := &installTestProxy{}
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
		sum := sha256.Sum256(fp.srv.Certificate().Raw)
		json.NewEncoder(w).Encode(map[string]any{
			"needed":      true,
			"rootUrl":     "/trust/root.crt",
			"fingerprint": strings.ToUpper(hex.EncodeToString(sum[:])),
		})
	})
	mux.HandleFunc("/trust/root.crt", func(w http.ResponseWriter, r *http.Request) {
		pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: fp.srv.Certificate().Raw})
	})
	mux.HandleFunc("/api/v1/probe", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"reachable": true, "https": false})
	})
	mux.HandleFunc("/api/v1/hosts", func(w http.ResponseWriter, r *http.Request) {
		fp.mu.Lock()
		defer fp.mu.Unlock()
		if r.Method == http.MethodPost {
			var in struct {
				Name string `json:"name"`
				Ref  string `json:"ref"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			h := providerHost{
				ID:   "h-" + in.Name,
				Name: in.Name,
				URL:  "https://" + in.Name + ".apps.test/",
				Ref:  in.Ref,
			}
			fp.hosts = append(fp.hosts, h)
			json.NewEncoder(w).Encode(h)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"hosts": fp.hosts})
	})
	mux.HandleFunc("/api/v1/hosts/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	fp.srv = httptest.NewUnstartedServer(mux)
	fp.srv.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t, "example.com")}}
	fp.srv.StartTLS()
	t.Cleanup(fp.srv.Close)

	if err := saveNamesLinkKey(root, "k"); err != nil {
		t.Fatal(err)
	}
	st := loadSettings(root)
	st.NamesLink = &NamesLink{URL: fp.srv.URL, ProxyName: "example.com"}
	if err := saveSettings(root, st); err != nil {
		t.Fatal(err)
	}
	s := &server{
		manager:   stack.NewManager(filepath.Join(root, "stacks")),
		fjordRoot: root,
		hist:      history.New(root),
	}
	p, err := s.findProvider(context.Background())
	if err != nil || p == nil {
		t.Fatalf("findProvider: p=%v err=%v", p, err)
	}
	if _, _, err := p.status(context.Background()); err != nil {
		t.Fatalf("pin linked provider: %v", err)
	}
	return s, fp
}

func seedNameEnvStack(t *testing.T, s *server, name, eng, port, director string) *stack.Stack {
	t.Helper()
	compose := "services:\n  sabnzbd:\n    image: repo/sabnzbd:latest\n    ports:\n      - \"" + port + ":8080\"\n" +
		"x-fjord:\n  web_port: \"" + port + "\"\n  name_env:\n    HOST_ALLOWLIST: \"{names}\"\n"
	if err := s.manager.Save(&stack.Stack{Name: name, Compose: compose, Env: "PUID=1000\n", Director: director}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.SaveState(name, &stack.State{SchemaVersion: 1, Engine: eng, DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}
	st, _ := s.manager.Get(name)
	return st
}

func TestApplyNameEnvWaitsForInstallingLockAndClearsPending(t *testing.T) {
	s, f := setupLinkedProxyServer(t)
	backend := &nameEnvInstallBackend{Backend: engine.Unavailable("podman")}
	s.backends = map[string]engine.Backend{"podman": backend}
	seedNameEnvStack(t, s, "sabnzbd", "podman", "8085", "")
	f.mu.Lock()
	f.hosts = []providerHost{{ID: "h1", Name: "sabnzbd", URL: "https://sabnzbd.apps.test/", Ref: nameRef("sabnzbd")}}
	f.mu.Unlock()

	unlock, ok := lockStackAs("sabnzbd", "installing")
	if !ok {
		t.Fatal("lockStackAs installing failed")
	}
	go func() { time.Sleep(120 * time.Millisecond); unlock() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.applyNameEnv(ctx, "sabnzbd"); err != nil {
		t.Fatalf("applyNameEnv: %v", err)
	}
	after, _ := s.manager.Get("sabnzbd")
	if !strings.Contains(after.Env, "HOST_ALLOWLIST=sabnzbd.apps.test") || !strings.Contains(after.Compose, "HOST_ALLOWLIST") {
		t.Fatalf("missing HOST_ALLOWLIST in env/compose:\n%s\n%s", after.Env, after.Compose)
	}
	if got := backend.recreatedServices(); !reflect.DeepEqual(got, []string{"sabnzbd"}) {
		t.Fatalf("recreated = %v, want [sabnzbd]", got)
	}
	if state, _ := s.manager.LoadState("sabnzbd"); state == nil || len(state.PendingServices) != 0 {
		t.Fatalf("PendingServices = %+v, want empty after recreate", state)
	}
}

func TestLockStackForNameEnvWaitsAcrossMidUnlockWindow(t *testing.T) {
	u, ok := lockStack("sab-mid-unlock")
	if !ok {
		t.Fatal("lockStack failed")
	}
	go func() { time.Sleep(80 * time.Millisecond); u() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unlock, got := lockStackForNameEnv(ctx, "sab-mid-unlock")
	if !got {
		t.Fatal("expected lockStackForNameEnv to wait across nil-busy unlock window")
	}
	unlock()
}

func TestNameAfterTakesOverInstallWatchAndAppliesNameEnv(t *testing.T) {
	s, _ := setupLinkedProxyServer(t)
	backend := &nameEnvInstallBackend{Backend: engine.Unavailable("podman")}
	s.backends = map[string]engine.Backend{"podman": backend}
	st := seedNameEnvStack(t, s, "sab2", "podman", "8086", "")

	unlock, ok := lockStackAs("sab2", "installing")
	if !ok {
		t.Fatal("lockStackAs installing failed")
	}
	pr, pw := io.Pipe()
	wctx := watchable(context.Background(), "sab2")
	watchStop := make(chan struct{})
	go func() {
		defer pw.Close()
		_, _ = pw.Write([]byte("Starting sab2_1\n" + engine.WatchStartPrefix + "sab2 stays up for 1m0s\n"))
		engine.WatchStarted(wctx, func() { close(watchStop) })
		select {
		case <-watchStop:
			_, _ = pw.Write([]byte(engine.WatchEndedLine + "\n"))
		case <-time.After(5 * time.Second):
		}
	}()

	out := s.nameAfter(context.Background(), st, "sab2", "http://127.0.0.1:3567", pr)
	streamBytes, _ := io.ReadAll(out)
	_ = out.Close()
	unlock()

	if !strings.Contains(string(streamBytes), "[fjord] sab2 is at https://sab2.apps.test\n") {
		t.Fatalf("install output missing assigned name:\n%s", string(streamBytes))
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		after, _ := s.manager.Get("sab2")
		state, _ := s.manager.LoadState("sab2")
		if after != nil && strings.Contains(after.Env, "HOST_ALLOWLIST=sab2.apps.test") &&
			reflect.DeepEqual(backend.recreatedServices(), []string{"sabnzbd"}) &&
			state != nil && len(state.PendingServices) == 0 && loadBusy("sab2") == nil {
			return
		}
	}
	t.Fatalf("timed out waiting for name_env recreate: recreated=%v", backend.recreatedServices())
}

func TestApplyNameEnvSkipsNonRecreatorEngineCleanly(t *testing.T) {
	s, f := setupLinkedProxyServer(t)
	s.backends = map[string]engine.Backend{"appjail": engine.Unavailable("appjail")}
	seedNameEnvStack(t, s, "aj-sab", "appjail", "8080", "services:\n  sabnzbd:\n    name: aj_sab\n")
	f.mu.Lock()
	f.hosts = []providerHost{{ID: "h1", Name: "aj-sab", URL: "https://aj-sab.apps.test/", Ref: nameRef("aj-sab")}}
	f.mu.Unlock()
	if err := s.applyNameEnv(context.Background(), "aj-sab"); err != nil {
		t.Fatalf("applyNameEnv on appjail: %v", err)
	}
	after, _ := s.manager.Get("aj-sab")
	if strings.Contains(after.Env, "HOST_ALLOWLIST") {
		t.Fatalf("expected non-Recreator engine to skip half-applied .env edit, got:\n%s", after.Env)
	}
	if state, _ := s.manager.LoadState("aj-sab"); state == nil || len(state.PendingServices) != 0 {
		t.Fatalf("expected zero PendingServices on non-Recreator engine, got %+v", state)
	}
}
