package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
)

// The pasted link carries the proxy's address and the code; an address
// with the code typed beside it works too; junk is refused with a hint.
func TestParseLink(t *testing.T) {
	base, code, err := parseLink("https://proxy.apps.lan/link#code=hxfy-4v5y-4zrv-uv43", "")
	if err != nil || base != "https://proxy.apps.lan" || code != "HXFY-4V5Y-4ZRV-UV43" {
		t.Fatalf("link: %q %q %v", base, code, err)
	}
	base, code, err = parseLink("192.168.4.103:8443", "ABCD-EFGH")
	if err != nil || base != "https://192.168.4.103:8443" || code != "ABCD-EFGH" {
		t.Fatalf("address + code: %q %q %v", base, code, err)
	}
	if _, _, err := parseLink("https://proxy.apps.lan/", ""); err == nil || !strings.Contains(err.Error(), "no code") {
		t.Fatalf("no code: %v", err)
	}
	if _, _, err := parseLink("", ""); err == nil {
		t.Fatal("empty accepted")
	}
}

// Refs carry this fjord's id; the ones written before the id existed carry
// the host's name, and both are this fjord's.
func TestOwnKeyTakesTheIdAndTheOldHostForm(t *testing.T) {
	instanceID = "k7f3a9b2c1d0"
	if nameRef("zensical") != "fjord:k7f3a9b2c1d0:zensical" {
		t.Fatalf("ref: %s", nameRef("zensical"))
	}
	if k, ok := ownKey("fjord:k7f3a9b2c1d0:crafting-apps/photocraft"); !ok || k != "crafting-apps/photocraft" {
		t.Fatalf("own by id: %q %v", k, ok)
	}
	host, _ := os.Hostname()
	if k, ok := ownKey("fjord:" + strings.SplitN(host, ".", 2)[0] + ":zensical"); !ok || k != "zensical" {
		t.Fatalf("own by host: %q %v", k, ok)
	}
	if _, ok := ownKey("fjord:someone-else:zensical"); ok {
		t.Fatal("another fjord's ref taken as ours")
	}
}

// The id is made once and kept; the name starts as the host's.
func TestEnsureInstanceIsStable(t *testing.T) {
	root := t.TempDir()
	a := ensureInstance(root)
	b := ensureInstance(root)
	if a.ID == "" || a.ID != b.ID || a.Name == "" || a.Label() != "fjord on "+a.Name {
		t.Fatalf("instance: %+v %+v", a, b)
	}
}

func TestProviderClientDisablesKeepAlives(t *testing.T) {
	cl := (&provider{}).client()
	tr, ok := cl.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", cl.Transport)
	}
	if !tr.DisableKeepAlives {
		t.Fatal("expected DisableKeepAlives=true on per-call provider transport")
	}
}

func newReconnectTestProxy(t *testing.T, initialKey string) (*httptest.Server, *atomic.Value, *atomic.Int32, *atomic.Bool) {
	t.Helper()
	var acceptedKey atomic.Value
	acceptedKey.Store(initialKey)
	var statusOverride atomic.Int32
	var failTrust atomic.Bool

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/pair":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"key":       "new-key",
				"proxyName": "example.com",
				"domain":    "apps.test",
			})
			acceptedKey.Store("new-key")
			return
		case r.URL.Path == "/api/v1/trust":
			if failTrust.Load() {
				http.NotFound(w, r)
				return
			}
			sum := sha256.Sum256(srv.Certificate().Raw)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"needed":      true,
				"rootUrl":     "/trust/root.crt",
				"fingerprint": strings.ToUpper(hex.EncodeToString(sum[:])),
			})
			return
		case r.URL.Path == "/trust/root.crt":
			_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
			return
		case r.URL.Path == "/api/v1/status":
			if code := statusOverride.Load(); code != 0 {
				http.Error(w, "upstream error", int(code))
				return
			}
			want := "Bearer " + acceptedKey.Load().(string)
			if r.Header.Get("Authorization") != want {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"setup":     map[string]any{"complete": true},
				"domain":    "apps.test",
				"proxyName": "example.com",
				"trustUrl":  "http://example.com/trust",
			})
			return
		case r.URL.Path == "/api/v1/hosts":
			want := "Bearer " + acceptedKey.Load().(string)
			if r.Header.Get("Authorization") != want {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"hosts": []any{}})
			return
		case r.URL.Path == "/api/v1/me":
			w.WriteHeader(http.StatusNoContent)
			return
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &acceptedKey, &statusOverride, &failTrust
}

func TestHandleNamesLinkReconnectsDisconnectedLocalProvider(t *testing.T) {
	srv, acceptedKey, statusOverride, _ := newReconnectTestProxy(t, "old-key")

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, portStr, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(portStr)

	root := t.TempDir()
	stacks := filepath.Join(root, "stacks")
	stackDir := filepath.Join(stacks, "reverse-proxy")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "compose.yaml"), []byte("services:\n  proxy:\n    image: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, ".env"), []byte("RP_PAIRING_KEY=old-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "state.json"), []byte(`{"schema_version":1,"engine":"podman","origin":{"type":"catalog","app_id":"reverse-proxy"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	namesManifests.Lock()
	prevManifests := namesManifests.byApp
	namesManifests.byApp = map[string]namesManifest{"reverse-proxy": {rp: &manifest.NamesProvider{Port: port, Key: "${RP_PAIRING_KEY}"}, at: time.Now()}}
	namesManifests.Unlock()
	t.Cleanup(func() {
		namesManifests.Lock()
		namesManifests.byApp = prevManifests
		namesManifests.Unlock()
	})

	status := engine.StackStatus{
		State:      "running",
		Containers: []engine.ContainerStatus{{Name: "reverse-proxy_proxy_1", Service: "proxy", State: "running", Address: host}},
	}
	s := &server{
		manager:   stack.NewManager(stacks),
		fjordRoot: root,
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": statusEngine{engine.Unavailable("podman"), status}},
	}
	ensureInstance(root)

	// Use an unreachable public hostname in the pasted link to prove local
	// reconnect redeems directly against the local container endpoint (p.base).
	linkBody := `{"link":"https://proxy.example.invalid/link#code=ABCD-EFGH"}`

	// 1. Healthy local stack provider refuses POST /api/names/link with the guard message.
	rr1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/api/names/link", strings.NewReader(linkBody))
	s.handleNamesLink(rr1, req1)
	if rr1.Code != http.StatusBadRequest || !strings.Contains(rr1.Body.String(), "a stack installed here") {
		t.Fatalf("healthy local provider link status=%d body=%q, want 400 containing 'a stack installed here'", rr1.Code, rr1.Body.String())
	}

	// 2. Non-401 error on the local provider (e.g. 500) is refused with an actionable message.
	statusOverride.Store(http.StatusInternalServerError)
	rrErr := httptest.NewRecorder()
	reqErr := httptest.NewRequest(http.MethodPost, "/api/names/link", strings.NewReader(linkBody))
	s.handleNamesLink(rrErr, reqErr)
	if rrErr.Code != http.StatusBadRequest || !strings.Contains(rrErr.Body.String(), "cannot be reached right now") {
		t.Fatalf("non-401 local provider status=%d body=%q, want 400 containing 'cannot be reached right now'", rrErr.Code, rrErr.Body.String())
	}
	statusOverride.Store(0)

	// 3. Once the proxy disconnects fjord (401), POST /api/names/link succeeds as a local stack key override.
	acceptedKey.Store("rotated-key")
	rr2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/names/link", strings.NewReader(linkBody))
	s.handleNamesLink(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("disconnected local provider reconnect status = %d body=%q, want 200", rr2.Code, rr2.Body.String())
	}
	var got struct {
		Provider     string `json:"provider"`
		Ready        bool   `json:"ready"`
		Linked       bool   `json:"linked"`
		Disconnected bool   `json:"disconnected"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Provider != "reverse-proxy" || !got.Ready || got.Linked || got.Disconnected {
		t.Fatalf("after reconnect state = %+v, want provider=reverse-proxy ready=true linked=false disconnected=false", got)
	}
	if loadSettings(root).NamesLink != nil {
		t.Fatalf("local reconnect unexpectedly wrote NamesLink to settings: %+v", loadSettings(root).NamesLink)
	}
	if gotKey := loadNamesStackKey(root, "reverse-proxy"); gotKey != "new-key" {
		t.Fatalf("stack key override = %q, want new-key", gotKey)
	}

	// 4. Deleting the local proxy stack removes its stack key override alongside its pin.
	forgetProviderPin(root, "reverse-proxy")
	if gotKey := loadNamesStackKey(root, "reverse-proxy"); gotKey != "" {
		t.Fatalf("stack key override still present after forgetProviderPin: %q", gotKey)
	}
}

func TestHandleNamesLinkReconnectsDisconnectedHandLink(t *testing.T) {
	srv, acceptedKey, _, _ := newReconnectTestProxy(t, "old-key")

	root := t.TempDir()
	stacks := filepath.Join(root, "stacks")
	if err := os.MkdirAll(stacks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := saveNamesLinkKey(root, "old-key"); err != nil {
		t.Fatal(err)
	}
	st := loadSettings(root)
	st.NamesLink = &NamesLink{URL: srv.URL, ProxyName: "example.com"}
	st.SelfHTTPS = &SelfHTTPSSettings{Enabled: true, Hostname: "fjord.apps.test"}
	if err := saveSettings(root, st); err != nil {
		t.Fatal(err)
	}

	s := &server{
		manager:   stack.NewManager(stacks),
		fjordRoot: root,
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": engine.Unavailable("podman")},
	}
	ensureInstance(root)
	linkBody := `{"link":"` + srv.URL + `/link#code=ABCD-EFGH"}`

	// 1. Healthy hand link refuses POST /api/names/link and tells the user to unlink first.
	rr1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/api/names/link", strings.NewReader(linkBody))
	s.handleNamesLink(rr1, req1)
	if rr1.Code != http.StatusBadRequest || !strings.Contains(rr1.Body.String(), "unlink it first") {
		t.Fatalf("healthy hand link status=%d body=%q, want 400 containing 'unlink it first'", rr1.Code, rr1.Body.String())
	}

	// 2. Disconnected hand link (401) reconnects in place without tearing down SelfHTTPS.
	acceptedKey.Store("revoked-key")
	rr2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/names/link", strings.NewReader(linkBody))
	s.handleNamesLink(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("disconnected hand link reconnect status=%d body=%q, want 200", rr2.Code, rr2.Body.String())
	}
	var got struct {
		Ready        bool `json:"ready"`
		Linked       bool `json:"linked"`
		Disconnected bool `json:"disconnected"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !got.Ready || !got.Linked || got.Disconnected {
		t.Fatalf("after hand-link reconnect state = %+v, want ready=true linked=true disconnected=false", got)
	}
	if sh := loadSettings(root).SelfHTTPS; sh == nil || !sh.Enabled {
		t.Fatalf("SelfHTTPS was cleared on in-place hand-link reconnect: %+v", sh)
	}
}

func TestHandleNamesLinkTrustFailureLeavesDiskUntouched(t *testing.T) {
	srv, _, _, failTrust := newReconnectTestProxy(t, "old-key")
	failTrust.Store(true)

	root := t.TempDir()
	stacks := filepath.Join(root, "stacks")
	if err := os.MkdirAll(stacks, 0o755); err != nil {
		t.Fatal(err)
	}
	s := &server{
		manager:   stack.NewManager(stacks),
		fjordRoot: root,
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": engine.Unavailable("podman")},
	}
	ensureInstance(root)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/names/link", strings.NewReader(`{"link":"`+srv.URL+`/link#code=ABCD-EFGH"}`))
	s.handleNamesLink(rr, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "cannot take its root certificate") {
		t.Fatalf("trust failure status=%d body=%q, want 400 containing 'cannot take its root certificate'", rr.Code, rr.Body.String())
	}
	if loadSettings(root).NamesLink != nil {
		t.Fatalf("NamesLink was saved despite trust failure: %+v", loadSettings(root).NamesLink)
	}
	if _, err := os.Stat(namesLinkKeyPath(root)); !os.IsNotExist(err) {
		t.Fatalf("names-linked-key was written despite trust failure")
	}
}
