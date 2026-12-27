package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

func setupSelfHTTPSTestServer(t *testing.T, authMode, trustedProxy string) (*server, *fakeProxy, http.Handler, string) {
	t.Helper()
	oldInstanceID := instanceID
	instanceID = "test1234"
	t.Cleanup(func() { instanceID = oldInstanceID })

	oldHostIPs := hostIPv4sFn
	hostIPv4sFn = func() []string { return []string{"192.168.10.20"} }
	t.Cleanup(func() { hostIPv4sFn = oldHostIPs })

	root := t.TempDir()
	f := newFakeProxy(t, "pair-key")
	f.complete = true
	f.proxyName = "proxy.apps.test"

	if err := saveNamesLinkKey(root, "pair-key"); err != nil {
		t.Fatal(err)
	}
	if err := saveSettings(root, savedSettings{
		NamesLink: &NamesLink{URL: f.srv.URL, ProxyName: "proxy.apps.test"},
	}); err != nil {
		t.Fatal(err)
	}

	gate, err := newAuthGate(root, ":3567", authMode, trustedProxy)
	if err != nil {
		t.Fatal(err)
	}
	var sessionToken string
	if authMode != "none" {
		if err := gate.store.setAccount("admin", "correct horse battery", "", "host", false); err != nil {
			t.Fatal(err)
		}
		tok, err := gate.store.newSession("test", "192.168.10.50")
		if err != nil {
			t.Fatal(err)
		}
		sessionToken = tok
	}

	srv := &server{
		fjordRoot:  root,
		stacksDir:  filepath.Join(root, "stacks"),
		manager:    stack.NewManager(filepath.Join(root, "stacks")),
		live:       newLiveStatus(),
		listenAddr: ":3567",
		auth:       gate,
		hostAllow:  newDynamicHostAllow(newHostAllow("testbox", "", "")),
	}
	srv.selfHTTPS.proxyAddrsFn = func(context.Context, *provider) []string {
		return []string{"10.88.0.50"}
	}
	srv.initSelfHTTPS()

	api := http.NewServeMux()
	srv.routes(api)
	gate.routes(api)
	top := http.NewServeMux()
	top.HandleFunc("/healthz", srv.handleHealthz)
	top.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ui-ok"))
	})
	top.Handle("/api/", guardMutationsWith(srv.overTLS, api))
	top.Handle("/catalog/", api)

	handler := guardHost(srv.hostAllow, srv.requireHTTPS(gate.wrap(top)))
	return srv, f, handler, sessionToken
}

func wireFakeProxyForSelfHTTPS(t *testing.T, f *fakeProxy, rejectSelfAddr string) {
	t.Helper()
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.key {
			w.WriteHeader(401)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"setup":     map[string]any{"complete": f.complete},
			"domain":    "apps.test",
			"proxyName": f.proxyName,
			"trustUrl":  "http://" + f.proxyName + "/trust",
		})
	})
	mux.HandleFunc("/api/v1/trust", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	})
	mux.HandleFunc("/api/v1/probe", func(w http.ResponseWriter, r *http.Request) {
		addr := r.URL.Query().Get("address")
		out := map[string]any{"reachable": true, "https": false}
		if rejectSelfAddr != "" && addr == rejectSelfAddr {
			out["self"] = true
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
	})
	mux.HandleFunc("/api/v1/hosts", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.key {
			w.WriteHeader(401)
			return
		}
		if r.Method == http.MethodGet {
			mu.Lock()
			list := append([]providerHost(nil), f.list...)
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"hosts": list})
			return
		}
		if r.Method == http.MethodPost {
			var in struct {
				Name      string `json:"name"`
				Access    string `json:"access"`
				Ref       string `json:"ref"`
				OwnOrigin bool   `json:"ownOrigin"`
				Target    struct {
					Address         string `json:"address"`
					Port            int    `json:"port"`
					HTTPS           bool   `json:"https"`
					AcceptUntrusted bool   `json:"acceptUntrusted"`
				} `json:"target"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				w.WriteHeader(400)
				return
			}
			var h providerHost
			h.ID = "self-host-1"
			h.Name = in.Name
			h.Access = in.Access
			h.Ref = in.Ref
			h.OwnOrigin = in.OwnOrigin
			h.Target = in.Target
			h.URL = "https://" + in.Name + ".apps.test"
			mu.Lock()
			f.list = append(f.list, h)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(h)
			return
		}
		w.WriteHeader(405)
	})
	mux.HandleFunc("/api/v1/hosts/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.key {
			w.WriteHeader(401)
			return
		}
		if id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/hosts/"), "/icon"); ok {
			var b []byte
			if r.Body != nil {
				b = make([]byte, 1024)
				n, _ := r.Body.Read(b)
				b = b[:n]
			}
			mu.Lock()
			if f.icons == nil {
				f.icons = map[string][]byte{}
			}
			f.icons[id] = b
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": id, "icon": "abc.svg"})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/hosts/")
		if r.Method == http.MethodPut {
			var in struct {
				Name      string `json:"name"`
				Access    string `json:"access"`
				Ref       string `json:"ref"`
				OwnOrigin bool   `json:"ownOrigin"`
				Target    struct {
					Address         string `json:"address"`
					Port            int    `json:"port"`
					HTTPS           bool   `json:"https"`
					AcceptUntrusted bool   `json:"acceptUntrusted"`
				} `json:"target"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				w.WriteHeader(400)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for i := range f.list {
				if f.list[i].ID == id {
					f.list[i].Name = in.Name
					f.list[i].Access = in.Access
					f.list[i].Ref = in.Ref
					f.list[i].OwnOrigin = in.OwnOrigin
					f.list[i].Target = in.Target
					f.list[i].URL = "https://" + in.Name + ".apps.test"
					json.NewEncoder(w).Encode(f.list[i])
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodDelete {
			mu.Lock()
			f.deleted = append(f.deleted, id)
			var kept []providerHost
			for _, h := range f.list {
				if h.ID != id {
					kept = append(kept, h)
				}
			}
			f.list = kept
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(405)
	})
	f.srv.Config.Handler = mux
}

func doReq(h http.Handler, method, path, host, body, cookie, remoteIP string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if host != "" {
		r.Host = host
	} else {
		r.Host = "192.168.10.20:3567"
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	}
	if remoteIP == "" {
		remoteIP = "192.168.10.50"
	}
	r.RemoteAddr = remoteIP + ":54321"
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestSelfHTTPSPublishDynamicGuardHostAndUnpublish(t *testing.T) {
	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}

	// Before publishing, fjord.apps.test is rejected with 421.
	w := doReq(h, http.MethodGet, "/api/stacks", "fjord.apps.test", "", tok, "", nil)
	if w.Code != http.StatusMisdirectedRequest {
		t.Fatalf("before publish Host fjord.apps.test: got %d, want 421", w.Code)
	}

	// Publish self-HTTPS.
	w = doReq(h, http.MethodPost, "/api/settings/self-https", "192.168.10.20:3567", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish failed: %d %s", w.Code, w.Body.String())
	}
	var st selfHTTPSStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.Hostname != "fjord.apps.test" || st.HostID != "self-host-1" || st.RequireHTTPS {
		t.Fatalf("unexpected publish status: %+v", st)
	}
	if len(f.list) != 1 || !f.list[0].OwnOrigin || f.list[0].Target.Address != "192.168.10.20" || f.list[0].Target.Port != 3567 {
		t.Fatalf("provider host record mismatch: %+v", f.list)
	}

	// Immediately allowed by dynamic guardHost without restart.
	w = doReq(h, http.MethodGet, "/api/stacks", "fjord.apps.test", "", tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("after publish Host fjord.apps.test: got %d (%s), want 200", w.Code, w.Body.String())
	}

	// Unpublish deletes provider record, clears settings, and removes from guardHost.
	w = doReq(h, http.MethodDelete, "/api/settings/self-https", "192.168.10.20:3567", "", tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("unpublish failed: %d %s", w.Code, w.Body.String())
	}
	if len(f.deleted) != 1 || f.deleted[0] != "self-host-1" {
		t.Fatalf("expected provider host delete, got %v", f.deleted)
	}
	if got := loadSettings(srv.fjordRoot).SelfHTTPS; got != nil {
		t.Fatalf("expected SelfHTTPS cleared from settings.json, got %+v", got)
	}
	w = doReq(h, http.MethodGet, "/api/stacks", "fjord.apps.test", "", tok, "192.168.10.50", nil)
	if w.Code != http.StatusMisdirectedRequest {
		t.Fatalf("after unpublish Host fjord.apps.test: got %d, want 421", w.Code)
	}
}

func savePinForTest(root string, f *fakeProxy) error {
	raw := f.srv.Certificate().Raw
	_ = os.MkdirAll(filepath.Join(root, "secrets"), 0o700)
	// Reuse provider.pinRoot via temporary provider or encode PEM directly.
	p := &provider{pinPath: filepath.Join(root, "secrets", "names-linked.json")}
	pemStr := "-----BEGIN CERTIFICATE-----\n" + encodeBase64Lines(raw) + "-----END CERTIFICATE-----\n"
	return p.savePin(&providerPin{TrustName: "example.com", Root: pemStr})
}

func encodeBase64Lines(b []byte) string {
	const tbl = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var out strings.Builder
	col := 0
	emit := func(ch byte) {
		out.WriteByte(ch)
		col++
		if col == 64 {
			out.WriteByte('\n')
			col = 0
		}
	}
	for i := 0; i < len(b); i += 3 {
		v := uint32(b[i]) << 16
		rem := len(b) - i
		if rem > 1 {
			v |= uint32(b[i+1]) << 8
		}
		if rem > 2 {
			v |= uint32(b[i+2])
		}
		emit(tbl[(v>>18)&0x3f])
		emit(tbl[(v>>12)&0x3f])
		if rem > 1 {
			emit(tbl[(v>>6)&0x3f])
		} else {
			emit('=')
		}
		if rem > 2 {
			emit(tbl[v&0x3f])
		} else {
			emit('=')
		}
	}
	if col != 0 {
		out.WriteByte('\n')
	}
	return out.String()
}

func TestSelfHTTPSPingCORSTrustedProxyAndSpoofRejection(t *testing.T) {
	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}

	// Publish self-HTTPS (fakeProxy runs on 127.0.0.1, which becomes a dynamically trusted proxy;
	// let's also add a non-loopback proxy IP 10.88.0.50 via sync/test so loopback exemption doesn't mask it).
	w := doReq(h, http.MethodPost, "/api/settings/self-https", "192.168.10.20:3567", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", w.Code, w.Body.String())
	}
	// Simulate paired proxy resolving to container IP 10.88.0.50.
	srv.auth.setDynamicProxies([]string{"10.88.0.50"})

	// 1. Spoofed X-Forwarded-Proto from untrusted LAN IP must NOT be treated as HTTPS.
	w = doReq(h, http.MethodGet, "/api/ping", "fjord.apps.test", "", "", "192.168.10.99", map[string]string{
		"X-Forwarded-Proto": "https",
		"X-Forwarded-For":   "1.2.3.4",
		"Origin":            "http://192.168.10.20:3567",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("ping status = %d", w.Code)
	}
	var pingResp struct {
		OK    bool `json:"ok"`
		HTTPS bool `json:"https"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &pingResp)
	if !pingResp.OK || pingResp.HTTPS {
		t.Fatalf("spoofed X-Forwarded-Proto accepted: %+v", pingResp)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "http://192.168.10.20:3567" {
		t.Fatalf("ACAO = %q, want http://192.168.10.20:3567", got)
	}

	// 2. Trusted proxy IP with X-Forwarded-Proto: https IS recognized as HTTPS and honors X-Forwarded-For.
	w = doReq(h, http.MethodGet, "/api/ping", "fjord.apps.test", "", "", "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
		"X-Forwarded-For":   "192.168.10.77",
		"Origin":            "http://192.168.10.20:3567",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("trusted ping status = %d", w.Code)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &pingResp)
	if !pingResp.OK || !pingResp.HTTPS {
		t.Fatalf("trusted proxy X-Forwarded-Proto not recognized: %+v", pingResp)
	}
	reqForAddr := httptest.NewRequest(http.MethodGet, "/", nil)
	reqForAddr.RemoteAddr = "10.88.0.50:4444"
	reqForAddr.Header.Set("X-Forwarded-For", "192.168.10.77")
	if got := srv.auth.clientAddr(reqForAddr); got != "192.168.10.77" {
		t.Fatalf("clientAddr behind dynamic proxy = %q, want 192.168.10.77", got)
	}

	// 3. Preflight OPTIONS from allowed origin works; untrusted origin gets no ACAO header.
	w = doReq(h, http.MethodOptions, "/api/ping", "fjord.apps.test", "", "", "10.88.0.50", map[string]string{
		"Origin": "https://fjord.apps.test",
	})
	if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "https://fjord.apps.test" {
		t.Fatalf("OPTIONS allowed origin: code=%d acao=%q", w.Code, w.Header().Get("Access-Control-Allow-Origin"))
	}
	w = doReq(h, http.MethodGet, "/api/ping", "fjord.apps.test", "", "", "10.88.0.50", map[string]string{
		"Origin": "https://evil.example",
	})
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("untrusted origin got ACAO %q", got)
	}
}

func TestSelfHTTPS60sAutoRevertAndConfirmFlow(t *testing.T) {
	oldWindow := selfHTTPSConfirmWindow
	selfHTTPSConfirmWindow = 60 * time.Millisecond
	t.Cleanup(func() { selfHTTPSConfirmWindow = oldWindow })

	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}

	// Cannot enable RequireHTTPS before publishing.
	w := doReq(h, http.MethodPost, "/api/settings/self-https/require", "", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("require before publish: got %d, want 409", w.Code)
	}

	// Publish first.
	w = doReq(h, http.MethodPost, "/api/settings/self-https", "", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", w.Code, w.Body.String())
	}
	srv.auth.setDynamicProxies([]string{"10.88.0.50"})

	// Turn RequireHTTPS ON -> enters pending window immediately, NOT persisted as true yet.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require on: %d %s", w.Code, w.Body.String())
	}
	var st selfHTTPSStatus
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if !st.RequireHTTPS || !st.PendingConfirm {
		t.Fatalf("expected pending confirmation state, got %+v", st)
	}
	if disk := loadSettings(srv.fjordRoot).SelfHTTPS; disk == nil || disk.RequireHTTPS {
		t.Fatalf("RequireHTTPS must NOT persist before confirmation: %+v", disk)
	}

	// While pending, plain HTTP from off-host LAN peer is blocked with clear message.
	w = doReq(h, http.MethodGet, "/api/stacks", "192.168.10.20:3567", "", tok, "192.168.10.50", nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "https://fjord.apps.test") || !strings.Contains(w.Body.String(), "fjord allow-http") {
		t.Fatalf("off-host plain HTTP during pending: code=%d body=%q", w.Code, w.Body.String())
	}
	// Spoofed X-Forwarded-Proto from untrusted LAN peer is still blocked.
	w = doReq(h, http.MethodGet, "/api/stacks", "fjord.apps.test", "", tok, "192.168.10.99", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("spoofed X-Forwarded-Proto bypassed requireHTTPS: %d", w.Code)
	}
	// Loopback, Unix socket, /healthz, and /api/ping are always exempt.
	if w := doReq(h, http.MethodGet, "/api/stacks", "127.0.0.1:3567", "", tok, "127.0.0.1", nil); w.Code != http.StatusOK {
		t.Fatalf("loopback exempt failed: %d", w.Code)
	}
	if w := doReq(h, http.MethodGet, "/healthz", "192.168.10.20:3567", "", "", "192.168.10.50", nil); w.Code != http.StatusOK {
		t.Fatalf("/healthz exempt failed: %d", w.Code)
	}
	if w := doReq(h, http.MethodGet, "/api/ping", "192.168.10.20:3567", "", "", "192.168.10.50", nil); w.Code != http.StatusOK {
		t.Fatalf("/api/ping exempt failed: %d", w.Code)
	}
	sockReq := httptest.NewRequest(http.MethodGet, "/api/stacks", nil)
	sockReq.Host = "localhost"
	sockReq = sockReq.WithContext(withLocalSocket(sockReq.Context()))
	sockRec := httptest.NewRecorder()
	h.ServeHTTP(sockRec, sockReq)
	if sockRec.Code != http.StatusOK {
		t.Fatalf("local socket exempt failed: %d", sockRec.Code)
	}

	// Wait for auto-revert timer to expire.
	deadline := time.Now().Add(2 * time.Second)
	for srv.isRequireHTTPSEnforced() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.isRequireHTTPSEnforced() {
		t.Fatal("RequireHTTPS did not auto-revert after confirmation window elapsed")
	}
	// Off-host plain HTTP works again automatically.
	w = doReq(h, http.MethodGet, "/api/stacks", "192.168.10.20:3567", "", tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("after auto-revert: got %d, want 200", w.Code)
	}
	// Late confirm fails.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "fjord.apps.test", `{}`, tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("expired confirm: got %d, want 409", w.Code)
	}

	// Now re-enable and confirm over HTTPS.
	selfHTTPSConfirmWindow = 2 * time.Second
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require on again: %d", w.Code)
	}
	// Confirm over plain HTTP (loopback without TLS/proxy) must be refused.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "127.0.0.1:3567", `{}`, tok, "127.0.0.1", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("confirm without HTTPS: got %d, want 403", w.Code)
	}
	// Confirm over trusted proxy HTTPS succeeds and persists to settings.json.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "fjord.apps.test", `{}`, tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm over HTTPS failed: %d %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if !st.RequireHTTPS || st.PendingConfirm {
		t.Fatalf("after confirm: %+v", st)
	}
	if disk := loadSettings(srv.fjordRoot).SelfHTTPS; disk == nil || !disk.RequireHTTPS {
		t.Fatalf("confirmed RequireHTTPS not persisted: %+v", disk)
	}

	// Turn off immediately persists false.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "fjord.apps.test", `{"require":false}`, tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("turn off failed: %d %s", w.Code, w.Body.String())
	}
	if srv.isRequireHTTPSEnforced() {
		t.Fatal("RequireHTTPS still active after turning off")
	}
	if disk := loadSettings(srv.fjordRoot).SelfHTTPS; disk == nil || disk.RequireHTTPS {
		t.Fatalf("RequireHTTPS still true on disk: %+v", disk)
	}
}

func TestSelfHTTPSRefusesAuthNoneWithoutTrustedProxy(t *testing.T) {
	srv, _, _, _ := setupSelfHTTPSTestServer(t, "password", "")
	// Re-create gate listening on loopback with no trusted proxies.
	gate, err := newAuthGate(srv.fjordRoot, "127.0.0.1:3567", "none", "")
	if err != nil {
		t.Fatal(err)
	}
	srv.auth = gate
	srv.selfHTTPS.proxyAddrsFn = func(context.Context, *provider) []string { return nil }
	// Clear proxy addrs and verify canRequireHTTPS blocks when no trusted proxy exists.
	gate.setDynamicProxies(nil)
	if ok, _ := srv.canRequireHTTPS(context.Background(), savedSettings{
		SelfHTTPS: &SelfHTTPSSettings{Enabled: true, Hostname: "fjord.apps.test"},
	}); ok {
		t.Fatal("expected canRequireHTTPS=false when FJORD_AUTH=none has no trusted proxies")
	}
}

func TestUnlinkCleansUpSelfHTTPS(t *testing.T) {
	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}
	w := doReq(h, http.MethodPost, "/api/settings/self-https", "", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d", w.Code)
	}
	srv.auth.setDynamicProxies([]string{"10.88.0.50"})
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require: %d", w.Code)
	}
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "fjord.apps.test", `{}`, tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm: %d", w.Code)
	}

	// Unlink over HTTPS (or local socket).
	w = doReq(h, http.MethodDelete, "/api/names/link", "fjord.apps.test", "", tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("unlink: %d %s", w.Code, w.Body.String())
	}
	if srv.isRequireHTTPSEnforced() {
		t.Fatal("RequireHTTPS still enforced after unlink")
	}
	if st := loadSettings(srv.fjordRoot); st.SelfHTTPS != nil || st.NamesLink != nil {
		t.Fatalf("expected SelfHTTPS and NamesLink cleared: %+v", st)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "self-host-1" {
		t.Fatalf("expected host deleted on unlink, got %v", f.deleted)
	}
}

func TestSelfHTTPSRestartRevertsUnconfirmedAndKeepsConfirmed(t *testing.T) {
	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}
	w := doReq(h, http.MethodPost, "/api/settings/self-https", "", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d", w.Code)
	}
	srv.auth.setDynamicProxies([]string{"10.88.0.50"})

	// Pending state is in memory only; simulating a restart reverts to false.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require: %d", w.Code)
	}
	srv.initSelfHTTPS()
	if srv.isRequireHTTPSEnforced() {
		t.Fatal("unconfirmed RequireHTTPS survived simulated restart")
	}

	// Confirmed state persists across restart.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require: %d", w.Code)
	}
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "fjord.apps.test", `{}`, tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm: %d", w.Code)
	}
	srv.selfHTTPS.mu.Lock()
	srv.selfHTTPS.requireHTTPS = false
	srv.selfHTTPS.mu.Unlock()
	srv.initSelfHTTPS()
	if !srv.isRequireHTTPSEnforced() {
		t.Fatal("confirmed RequireHTTPS did not persist across simulated restart")
	}
}

func TestResolveProviderAddrs(t *testing.T) {
	srv := &server{}
	p := &provider{
		base:       "https://10.88.0.15:8443",
		stackAddrs: []string{"192.168.4.20", "10.88.0.15"},
	}
	got := srv.resolveProviderAddrs(context.Background(), p)
	want := "192.168.4.20,10.88.0.15"
	if strings.Join(got, ",") != want {
		t.Fatalf("resolveProviderAddrs = %v, want %s", got, want)
	}
}

func TestSelfHTTPSLocalHostNetworkProxyOverTLS(t *testing.T) {
	oldLookup := lookupHostIPsFn
	lookupHostIPsFn = func(_ context.Context, host string) ([]net.IP, error) {
		switch host {
		case "local-proxy.apps.test":
			return []net.IP{net.ParseIP("192.168.10.20")}, nil
		case "remote-proxy.apps.test":
			return []net.IP{net.ParseIP("192.168.10.30")}, nil
		default:
			return nil, nil
		}
	}
	t.Cleanup(func() { lookupHostIPsFn = oldLookup })

	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}
	srv.selfHTTPS.proxyAddrsFn = nil

	// Remote linked proxy must NOT add loopback addresses.
	remoteAddrs := srv.resolveProviderAddrs(context.Background(), &provider{base: "https://remote-proxy.apps.test:443"})
	if slices.Contains(remoteAddrs, "127.0.0.1") || slices.Contains(remoteAddrs, "::1") {
		t.Fatalf("remote proxy unexpectedly trusted loopback: %v", remoteAddrs)
	}

	// Local host-network proxy resolving to host LAN IP MUST include loopback.
	localAddrs := srv.resolveProviderAddrs(context.Background(), &provider{base: "https://local-proxy.apps.test:443"})
	if !slices.Contains(localAddrs, "192.168.10.20") || !slices.Contains(localAddrs, "127.0.0.1") || !slices.Contains(localAddrs, "::1") {
		t.Fatalf("local host-network proxy missing loopback trust: %v", localAddrs)
	}

	// Publish and apply resolved local proxy addresses.
	w := doReq(h, http.MethodPost, "/api/settings/self-https", "192.168.10.20:3567", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", w.Code, w.Body.String())
	}
	srv.auth.setDynamicProxies(localAddrs)

	// Enable RequireHTTPS pending window.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "192.168.10.20:3567", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require on: %d %s", w.Code, w.Body.String())
	}

	// Local proxy forwarding via 127.0.0.1 with X-Forwarded-Proto: https gets https:true,
	// real X-Forwarded-For client IP, Secure login cookie, and passes confirm.
	w = doReq(h, http.MethodGet, "/api/ping", "fjord.apps.test", "", "", "127.0.0.1", map[string]string{
		"X-Forwarded-Proto": "https",
		"X-Forwarded-For":   "192.168.10.50",
	})
	var pr struct {
		OK    bool `json:"ok"`
		HTTPS bool `json:"https"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &pr)
	if !pr.OK || !pr.HTTPS {
		t.Fatalf("local 127.0.0.1 proxy ping = %+v, want https:true", pr)
	}

	loginW := doReq(h, http.MethodPost, "/api/auth/login", "fjord.apps.test", `{"user":"admin","password":"correct horse battery"}`, "", "127.0.0.1", map[string]string{
		"X-Forwarded-Proto": "https",
		"X-Forwarded-For":   "192.168.10.50",
		"Origin":            "https://fjord.apps.test",
	})
	if loginW.Code != http.StatusOK {
		t.Fatalf("login via local proxy failed: %d %s", loginW.Code, loginW.Body.String())
	}
	cookies := loginW.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("expected Secure session cookie via local proxy, got %+v", cookies)
	}

	// Confirm via local 127.0.0.1 proxy succeeds.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "fjord.apps.test", `{}`, cookies[0].Value, "127.0.0.1", map[string]string{
		"X-Forwarded-Proto": "https",
		"X-Forwarded-For":   "192.168.10.50",
		"Origin":            "https://fjord.apps.test",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm via local proxy failed: %d %s", w.Code, w.Body.String())
	}

	// Off-host LAN client spoofing X-Forwarded-Proto is still blocked.
	w = doReq(h, http.MethodGet, "/api/stacks", "fjord.apps.test", "", tok, "192.168.10.99", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("off-host spoofed client bypassed requireHTTPS: %d", w.Code)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("requireHTTPS 403 missing Cache-Control: no-store, got %q", w.Header().Get("Cache-Control"))
	}
}

func TestSelfHTTPSProxyTerminatedCSRFAndOriginChecks(t *testing.T) {
	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}
	w := doReq(h, http.MethodPost, "/api/settings/self-https", "", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", w.Code, w.Body.String())
	}
	srv.auth.setDynamicProxies([]string{"10.88.0.50"})

	// Pending HTML 403 links straight to /#/settings/names.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require on: %d", w.Code)
	}
	htmlW := doReq(h, http.MethodGet, "/", "192.168.10.20:3567", "", tok, "192.168.10.50", map[string]string{"Accept": "text/html"})
	if htmlW.Code != http.StatusForbidden || !strings.Contains(htmlW.Body.String(), "https://fjord.apps.test/#/settings/names") {
		t.Fatalf("pending HTML 403 = %d %q", htmlW.Code, htmlW.Body.String())
	}

	// Downgrade CSRF (Origin: http:// over trusted HTTPS proxy) must be refused.
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "fjord.apps.test", `{}`, tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
		"Origin":            "http://fjord.apps.test",
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("http Origin over https proxy: got %d, want 403", w.Code)
	}

	// Cross-origin and mismatched port must be refused.
	for _, tc := range []struct{ host, origin string }{
		{"fjord.apps.test", "https://evil.example"},
		{"fjord.apps.test", "https://fjord.apps.test:8443"},
	} {
		w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", tc.host, `{}`, tok, "10.88.0.50", map[string]string{
			"X-Forwarded-Proto": "https",
			"Origin":            tc.origin,
		})
		if w.Code != http.StatusForbidden {
			t.Fatalf("host=%q origin=%q: got %d, want 403", tc.host, tc.origin, w.Code)
		}
	}

	// Proxy forwarding Host: fjord.apps.test:443 with Origin: https://fjord.apps.test must pass login and confirm.
	loginW := doReq(h, http.MethodPost, "/api/auth/login", "fjord.apps.test:443", `{"user":"admin","password":"correct horse battery"}`, "", "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
		"Origin":            "https://fjord.apps.test",
	})
	if loginW.Code != http.StatusOK {
		t.Fatalf("login with :443 Host failed: %d %s", loginW.Code, loginW.Body.String())
	}
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "fjord.apps.test:443", `{}`, tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
		"Origin":            "https://fjord.apps.test",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm with :443 Host failed: %d %s", w.Code, w.Body.String())
	}

	// /api/ping must not reflect arbitrary foreign IP origins or unexpected ports.
	for _, badOrigin := range []string{"http://1.2.3.4:3567", "https://fjord.apps.test:9999"} {
		w = doReq(h, http.MethodGet, "/api/ping", "fjord.apps.test", "", "", "10.88.0.50", map[string]string{
			"X-Forwarded-Proto": "https",
			"Origin":            badOrigin,
		})
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("bad ping Origin %q reflected ACAO %q", badOrigin, got)
		}
	}

	// Spoofed X-Forwarded-Proto on GET /api/names from untrusted peer must not poison s.origin.
	w = doReq(h, http.MethodGet, "/api/names", "192.168.10.20:3567", "", tok, "192.168.10.99", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("untrusted /api/names while RequireHTTPS on: got %d, want 403", w.Code)
	}
	_ = srv.disableRequireHTTPS()
	_ = doReq(h, http.MethodGet, "/api/names", "192.168.10.20:3567", "", tok, "192.168.10.99", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if got := srv.currentOrigin(); got != "http://192.168.10.20:3567" {
		t.Fatalf("spoofed X-Forwarded-Proto poisoned s.origin: got %q, want http://192.168.10.20:3567", got)
	}
}

func TestSelfHTTPSTimerGenerationAndConcurrency(t *testing.T) {
	oldWindow := selfHTTPSConfirmWindow
	t.Cleanup(func() { selfHTTPSConfirmWindow = oldWindow })

	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}
	w := doReq(h, http.MethodPost, "/api/settings/self-https", "", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d", w.Code)
	}
	srv.auth.setDynamicProxies([]string{"10.88.0.50"})

	// Toggle ON (short timer), immediately OFF, immediately ON (longer timer).
	selfHTTPSConfirmWindow = 50 * time.Millisecond
	srv.startRequireHTTPSPending()
	if err := srv.disableRequireHTTPS(); err != nil {
		t.Fatal(err)
	}
	selfHTTPSConfirmWindow = 400 * time.Millisecond
	srv.startRequireHTTPSPending()

	// Past the first timer's deadline, the second attempt MUST still be enforced.
	time.Sleep(110 * time.Millisecond)
	if !srv.isRequireHTTPSEnforced() {
		t.Fatal("old timer reverted the second RequireHTTPS attempt")
	}

	// Race confirmRequireHTTPS and disableRequireHTTPS: disk and memory must stay consistent.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = srv.confirmRequireHTTPS()
	}()
	go func() {
		defer wg.Done()
		_ = srv.disableRequireHTTPS()
	}()
	wg.Wait()

	mem := srv.isRequireHTTPSEnforced()
	disk := loadSettings(srv.fjordRoot).SelfHTTPS.RequireHTTPS
	if mem != disk {
		t.Fatalf("memory/disk divergence after concurrent confirm+disable: mem=%v disk=%v", mem, disk)
	}
}

func TestSelfHTTPSStaleProxySyncAfterUnlink(t *testing.T) {
	srv, _, _, _ := setupSelfHTTPSTestServer(t, "password", "")
	started := make(chan struct{})
	release := make(chan struct{})
	srv.selfHTTPS.proxyAddrsFn = func(context.Context, *provider) []string {
		close(started)
		<-release
		return []string{"10.88.0.77"}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.syncTrustedProxies(context.Background(), &provider{base: "https://proxy.apps.test"})
	}()

	<-started
	srv.clearSelfHTTPSRuntime()
	close(release)
	<-done

	if srv.auth.hasTrustedProxies() {
		t.Fatal("stale proxy sync resurrected dynamic trusted proxies after clearSelfHTTPSRuntime")
	}
}

func TestSelfHTTPSProxyIPChangeUpdatesDynProxiesAndSettings(t *testing.T) {
	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	curProxyIP := "10.88.0.50"
	srv.selfHTTPS.proxyAddrsFn = func(context.Context, *provider) []string {
		mu.Lock()
		defer mu.Unlock()
		return []string{curProxyIP}
	}

	// Publish and confirm RequireHTTPS while proxy is on 10.88.0.50.
	w := doReq(h, http.MethodPost, "/api/settings/self-https", "192.168.10.20:3567", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", w.Code, w.Body.String())
	}
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "192.168.10.20:3567", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require: %d %s", w.Code, w.Body.String())
	}
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "fjord.apps.test", `{}`, tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}

	// Unchanged ProxyAddrs must NOT rewrite settings.json unnecessarily.
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(settingsPath(srv.fjordRoot), past, past); err != nil {
		t.Fatal(err)
	}
	if err := srv.syncSelfHTTPS(context.Background()); err != nil {
		t.Fatalf("syncSelfHTTPS unchanged: %v", err)
	}
	fi, err := os.Stat(settingsPath(srv.fjordRoot))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(past) {
		t.Fatalf("settings.json was rewritten even though ProxyAddrs did not change: mtime=%v want=%v", fi.ModTime(), past)
	}

	// Verify events.go containerAddrsKey detects internal bridge IP changes.
	st1 := engine.StackStatus{Containers: []engine.ContainerStatus{{Name: "proxy_1", Addresses: map[string]string{"podman": "10.88.0.50"}}}}
	st2 := engine.StackStatus{Containers: []engine.ContainerStatus{{Name: "proxy_1", Addresses: map[string]string{"podman": "10.88.0.51"}}}}
	if containerAddrsKey(st1) == containerAddrsKey(st2) {
		t.Fatalf("containerAddrsKey failed to detect bridge IP change: %q", containerAddrsKey(st1))
	}

	// Simulate proxy container restarting onto a new bridge IP 10.88.0.51.
	mu.Lock()
	curProxyIP = "10.88.0.51"
	mu.Unlock()
	if err := srv.syncSelfHTTPS(context.Background()); err != nil {
		t.Fatalf("syncSelfHTTPS after proxy IP change: %v", err)
	}

	// Persisted ProxyAddrs and runtime dynProxies must both reflect 10.88.0.51.
	disk := loadSettings(srv.fjordRoot).SelfHTTPS
	if disk == nil || !slices.Equal(disk.ProxyAddrs, []string{"10.88.0.51"}) {
		t.Fatalf("persisted ProxyAddrs = %+v, want [10.88.0.51]", disk)
	}
	// New proxy IP is trusted for HTTPS; old proxy IP is no longer trusted.
	w = doReq(h, http.MethodGet, "/api/stacks", "fjord.apps.test", "", tok, "10.88.0.51", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("request from new proxy IP 10.88.0.51: got %d (%s), want 200", w.Code, w.Body.String())
	}
	w = doReq(h, http.MethodGet, "/api/stacks", "fjord.apps.test", "", tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("request from stale proxy IP 10.88.0.50: got %d, want 403", w.Code)
	}
}

func TestSelfHTTPSHostIPChangeRepointsTargetWhileRequireHTTPSActive(t *testing.T) {
	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}

	var ipMu sync.Mutex
	hostIP := "192.168.10.20"
	hostIPv4sFn = func() []string {
		ipMu.Lock()
		defer ipMu.Unlock()
		return []string{hostIP}
	}

	// Publish and confirm RequireHTTPS while host LAN IP is 192.168.10.20.
	w := doReq(h, http.MethodPost, "/api/settings/self-https", "192.168.10.20:3567", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", w.Code, w.Body.String())
	}
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "192.168.10.20:3567", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require: %d %s", w.Code, w.Body.String())
	}
	w = doReq(h, http.MethodPost, "/api/settings/self-https/confirm", "fjord.apps.test", `{}`, tok, "10.88.0.50", map[string]string{
		"X-Forwarded-Proto": "https",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	if !srv.isRequireHTTPSEnforced() {
		t.Fatal("expected RequireHTTPS active")
	}

	// Simulate host LAN IP changing via DHCP to 192.168.10.42.
	ipMu.Lock()
	hostIP = "192.168.10.42"
	ipMu.Unlock()

	// Start periodic sync loop and verify it re-points fjord-self and stops cleanly on cancel.
	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		srv.runSelfHTTPSSyncLoop(ctx, 15*time.Millisecond)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p := srv.linkedProvider()
		hosts, err := p.hosts(context.Background())
		if err == nil && len(hosts) == 1 && hosts[0].Target.Address == "192.168.10.42" && hosts[0].Target.Port == 3567 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	select {
	case <-loopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("runSelfHTTPSSyncLoop did not stop on context cancel")
	}

	p := srv.linkedProvider()
	hosts, err := p.hosts(context.Background())
	if err != nil {
		t.Fatalf("hosts: %v", err)
	}
	if len(hosts) != 1 || hosts[0].Target.Address != "192.168.10.42" || hosts[0].Target.Port != 3567 || !hosts[0].OwnOrigin {
		t.Fatalf("fjord-self target was not updated: %+v", hosts)
	}
	if !srv.isRequireHTTPSEnforced() {
		t.Fatal("RequireHTTPS should stay active after host IP sync")
	}
}

func TestSelfHTTPSCustomStacksDirRecoveryHint(t *testing.T) {
	srv, f, h, tok := setupSelfHTTPSTestServer(t, "password", "")
	wireFakeProxyForSelfHTTPS(t, f, "")
	if err := savePinForTest(srv.fjordRoot, f); err != nil {
		t.Fatal(err)
	}

	w := doReq(h, http.MethodPost, "/api/settings/self-https", "192.168.10.20:3567", `{"name":"fjord"}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("publish: %d", w.Code)
	}
	w = doReq(h, http.MethodPost, "/api/settings/self-https/require", "192.168.10.20:3567", `{"require":true}`, tok, "192.168.10.50", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("require: %d", w.Code)
	}

	// Custom stacksDir prints --stacks-dir <dir> in JSON, HTML, and plain text 403 responses.
	srv.stacksDir = "/srv/custom/stacks"
	wantCmd := "fjord allow-http --stacks-dir /srv/custom/stacks"
	if got := srv.allowHTTPCommand(); got != wantCmd {
		t.Fatalf("allowHTTPCommand = %q, want %q", got, wantCmd)
	}
	jsonW := doReq(h, http.MethodGet, "/api/stacks", "192.168.10.20:3567", "", tok, "192.168.10.50", nil)
	if jsonW.Code != http.StatusForbidden || !strings.Contains(jsonW.Body.String(), wantCmd) {
		t.Fatalf("JSON 403 missing custom stacks-dir hint: code=%d body=%q", jsonW.Code, jsonW.Body.String())
	}
	htmlW := doReq(h, http.MethodGet, "/", "192.168.10.20:3567", "", tok, "192.168.10.50", map[string]string{"Accept": "text/html"})
	if htmlW.Code != http.StatusForbidden || !strings.Contains(htmlW.Body.String(), "<code>"+wantCmd+"</code>") {
		t.Fatalf("HTML 403 missing custom stacks-dir hint: code=%d body=%q", htmlW.Code, htmlW.Body.String())
	}
	plainW := doReq(h, http.MethodGet, "/", "192.168.10.20:3567", "", tok, "192.168.10.50", nil)
	if plainW.Code != http.StatusForbidden || !strings.Contains(plainW.Body.String(), wantCmd) {
		t.Fatalf("plain 403 missing custom stacks-dir hint: code=%d body=%q", plainW.Code, plainW.Body.String())
	}

	// Default stacksDir omits --stacks-dir.
	srv.stacksDir = defaultStacksDir
	if got := srv.allowHTTPCommand(); got != "fjord allow-http" {
		t.Fatalf("default allowHTTPCommand = %q, want %q", got, "fjord allow-http")
	}
	defaultW := doReq(h, http.MethodGet, "/api/stacks", "192.168.10.20:3567", "", tok, "192.168.10.50", nil)
	if defaultW.Code != http.StatusForbidden || strings.Contains(defaultW.Body.String(), "--stacks-dir") {
		t.Fatalf("default stacksDir should not include --stacks-dir: %q", defaultW.Body.String())
	}
}

func TestResolveProviderAddrsNonHostNetBridgeProxy(t *testing.T) {
	oldHostIPs := hostIPv4sFn
	hostIPv4sFn = func() []string { return []string{"192.168.10.20"} }
	t.Cleanup(func() { hostIPv4sFn = oldHostIPs })

	oldLookup := lookupHostIPsFn
	lookupHostIPsFn = func(_ context.Context, host string) ([]net.IP, error) {
		if host == "local-proxy.apps.test" {
			return []net.IP{net.ParseIP("192.168.10.20")}, nil
		}
		return nil, nil
	}
	t.Cleanup(func() { lookupHostIPsFn = oldLookup })

	gate, err := newAuthGate(t.TempDir(), ":3567", "password", "")
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{auth: gate}

	// Non-hostnet local reverse proxy stack: base resolves to host LAN IP,
	// but stackAddrs holds only the container bridge IP. Must trust ONLY the
	// container IP, never loopback or the host LAN IP.
	bridgeProvider := &provider{
		Stack:      "reverse-proxy",
		base:       "https://local-proxy.apps.test:443",
		stackAddrs: []string{"10.88.0.15"},
	}
	got := srv.resolveProviderAddrs(context.Background(), bridgeProvider)
	if !slices.Equal(got, []string{"10.88.0.15"}) {
		t.Fatalf("non-hostnet bridge proxy addrs = %v, want [10.88.0.15]", got)
	}
	gate.setDynamicProxies(got)

	// Spoofed X-Forwarded-For from loopback or host LAN IP must be ignored.
	for _, peer := range []string{"127.0.0.1:4444", "192.168.10.20:4444"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = peer
		r.Header.Set("X-Forwarded-For", "198.51.100.7")
		wantPeer, _, _ := net.SplitHostPort(peer)
		if addr := gate.clientAddr(r); addr != wantPeer {
			t.Fatalf("peer %s spoofed clientAddr=%q, want %q", peer, addr, wantPeer)
		}
	}
	// Real proxy container IP IS trusted.
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.88.0.15:4444"
	r.Header.Set("X-Forwarded-For", "192.168.10.77")
	if addr := gate.clientAddr(r); addr != "192.168.10.77" {
		t.Fatalf("proxy container clientAddr=%q, want 192.168.10.77", addr)
	}

	// Host-networked local stack (providerEndpoint populates loopback + host IPs) keeps them.
	hostNetProvider := &provider{
		Stack:      "reverse-proxy",
		base:       "https://192.168.10.20:8443",
		stackAddrs: []string{"127.0.0.1", "::1", "192.168.10.20"},
	}
	gotHost := srv.resolveProviderAddrs(context.Background(), hostNetProvider)
	for _, want := range []string{"127.0.0.1", "::1", "192.168.10.20"} {
		if !slices.Contains(gotHost, want) {
			t.Fatalf("hostnet local proxy missing %s: %v", want, gotHost)
		}
	}
}

func TestTrustedRequestOriginRejectsSocketAndForeignIP(t *testing.T) {
	oldHostIPs := hostIPv4sFn
	hostIPv4sFn = func() []string { return []string{"192.168.10.20"} }
	t.Cleanup(func() { hostIPv4sFn = oldHostIPs })

	gate, err := newAuthGate(t.TempDir(), ":3567", "password", "10.88.0.50")
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{auth: gate}

	// Local Unix socket (fjordd.sock) must always return "".
	sockReq := httptest.NewRequest(http.MethodGet, "/api/names", nil)
	sockReq.Host = "localhost"
	sockReq = sockReq.WithContext(withLocalSocket(sockReq.Context()))
	if got := srv.trustedRequestOrigin(sockReq); got != "" {
		t.Fatalf("fjordd.sock trustedRequestOrigin = %q, want empty", got)
	}

	// Foreign IPv4, IPv6, and IPv4-mapped Host headers must return "".
	for _, foreignHost := range []string{"1.2.3.4:3567", "1.2.3.4", "[2001:db8::1]:3567", "[::ffff:1.2.3.4]:3567"} {
		req := httptest.NewRequest(http.MethodGet, "/api/names", nil)
		req.Host = foreignHost
		req.RemoteAddr = "192.168.10.50:5555"
		if got := srv.trustedRequestOrigin(req); got != "" {
			t.Fatalf("foreign Host %q trustedRequestOrigin = %q, want empty", foreignHost, got)
		}
	}

	// Own LAN IP and loopback IPs are accepted.
	ownReq := httptest.NewRequest(http.MethodGet, "/api/names", nil)
	ownReq.Host = "192.168.10.20:3567"
	ownReq.RemoteAddr = "192.168.10.50:5555"
	if got := srv.trustedRequestOrigin(ownReq); got != "http://192.168.10.20:3567" {
		t.Fatalf("own IP trustedRequestOrigin = %q, want http://192.168.10.20:3567", got)
	}

	loReq := httptest.NewRequest(http.MethodGet, "/api/names", nil)
	loReq.Host = "127.0.0.1:3567"
	loReq.RemoteAddr = "127.0.0.1:5555"
	if got := srv.trustedRequestOrigin(loReq); got != "http://127.0.0.1:3567" {
		t.Fatalf("loopback IP trustedRequestOrigin = %q, want http://127.0.0.1:3567", got)
	}

	// Named host behind trusted HTTPS proxy returns https origin.
	httpsReq := httptest.NewRequest(http.MethodGet, "/api/names", nil)
	httpsReq.Host = "fjord.apps.test"
	httpsReq.RemoteAddr = "10.88.0.50:5555"
	httpsReq.Header.Set("X-Forwarded-Proto", "https")
	if got := srv.trustedRequestOrigin(httpsReq); got != "https://fjord.apps.test" {
		t.Fatalf("trusted HTTPS host trustedRequestOrigin = %q, want https://fjord.apps.test", got)
	}
}
