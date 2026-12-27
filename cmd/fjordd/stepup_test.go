package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

func newStepUpTestServer(t *testing.T, mode, trusted string) (*server, http.Handler, *time.Time) {
	t.Helper()
	root := t.TempDir()
	ensureInstance(root)
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	g, err := newAuthGate(root, ":3567", mode, trusted)
	if err != nil {
		t.Fatal(err)
	}
	g.store.now = func() time.Time { return now }
	g.limit.now = func() time.Time { return now }

	be := &fakePersistentBackend{
		planTestBackend: planTestBackend{
			caps: engine.Capabilities{
				LinuxCompat:     true,
				PersistentJails: true,
				RestartPolicies: []string{"unless-stopped", "no"},
				RestartOnExit:   true,
			},
		},
	}
	srv := &server{
		manager:     stack.NewManager(filepath.Join(root, "stacks")),
		fjordRoot:   root,
		stacksDir:   filepath.Join(root, "stacks"),
		cat:         catalog.New(t.TempDir(), nil),
		hist:        history.New(root),
		backends:    map[string]engine.Backend{"podman": be},
		defEngine:   "podman",
		auth:        g,
		events:      newEventHub(),
		live:        newLiveStatus(),
		health:      newHealthMonitor(),
		platformsFn: builtHere,
	}
	mux := http.NewServeMux()
	g.routes(mux)
	srv.routes(mux)
	return srv, g.wrap(mux), &now
}

func backdateStepUp(t *testing.T, g *authGate, cookie string, at time.Time) {
	t.Helper()
	sid := sessionID(cookie)
	if err := g.store.change(func(f *authFile) error {
		s := f.Sessions[sid]
		if s == nil {
			t.Fatalf("session %s not found", sid)
		}
		s.StepUpAt = at
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func assertStepUpRequired(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", w.Code, w.Body.String())
	}
	var payload struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("expected JSON 403 step_up_required, got %q: %v", w.Body.String(), err)
	}
	if payload.Code != "step_up_required" || payload.Error == "" {
		t.Fatalf("unexpected 403 payload: %+v", payload)
	}
}

func enableStepUp(t *testing.T, h http.Handler, cookie string) {
	t.Helper()
	w := do(h, http.MethodPut, "/api/auth/step-up", `{"enabled":true}`, cookie, "")
	if w.Code != http.StatusOK {
		t.Fatalf("PUT /api/auth/step-up enabled=true: %d %s", w.Code, w.Body.String())
	}
}

func TestStepUpWindowLifecycleAndRateLimit(t *testing.T) {
	srv, h, now := newStepUpTestServer(t, "", "")
	cookie := setupAccount(t, srv.auth, h)

	// Step-up is opt-in (off by default); turning it on enables the 1-hour window.
	w := do(h, http.MethodGet, "/api/auth/step-up", "", cookie, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/auth/step-up default: %d %s", w.Code, w.Body.String())
	}
	var defaultStatus struct {
		Active  bool `json:"active"`
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &defaultStatus); err != nil || !defaultStatus.Active || defaultStatus.Enabled {
		t.Fatalf("unexpected default step-up status: %s (err=%v)", w.Body.String(), err)
	}
	enableStepUp(t, h, cookie)

	// Fresh account setup activates the 1-hour step-up window immediately.
	w = do(h, http.MethodGet, "/api/auth/step-up", "", cookie, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/auth/step-up after setup: %d %s", w.Code, w.Body.String())
	}
	var status struct {
		Active    bool   `json:"active"`
		ExpiresAt string `json:"expiresAt"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || !status.Active || status.ExpiresAt == "" {
		t.Fatalf("unexpected step-up status after setup: %s (err=%v)", w.Body.String(), err)
	}

	// Fresh login also activates the 1-hour window.
	loginW := do(h, http.MethodPost, "/api/auth/login", `{"user":"admin","password":"correct horse battery"}`, "", "")
	if loginW.Code != http.StatusOK {
		t.Fatalf("login: %d %s", loginW.Code, loginW.Body.String())
	}
	loginCookie := cookieOf(t, loginW)
	w = do(h, http.MethodGet, "/api/auth/step-up", "", loginCookie, "")
	_ = json.Unmarshal(w.Body.Bytes(), &status)
	if !status.Active {
		t.Fatalf("expected active step-up immediately after login: %s", w.Body.String())
	}

	// Advance clock by 61 minutes (simulating a stale 30-day session cookie).
	*now = now.Add(61 * time.Minute)
	w = do(h, http.MethodGet, "/api/auth/step-up", "", loginCookie, "")
	status = struct {
		Active    bool   `json:"active"`
		ExpiresAt string `json:"expiresAt"`
	}{}
	_ = json.Unmarshal(w.Body.Bytes(), &status)
	if status.Active {
		t.Fatalf("expected step-up inactive after 61m: %s", w.Body.String())
	}

	// Wrong password is rejected with 403 (not step_up_required) and rate-limited.
	for i := 0; i < signinFreeTries; i++ {
		bad := do(h, http.MethodPost, "/api/auth/step-up", `{"password":"wrong"}`, loginCookie, "10.1.2.3")
		if bad.Code != http.StatusForbidden {
			t.Fatalf("wrong step-up try %d: %d, want 403", i+1, bad.Code)
		}
		if strings.Contains(bad.Body.String(), "step_up_required") {
			t.Fatalf("wrong password must not return step_up_required: %s", bad.Body.String())
		}
	}
	throttled := do(h, http.MethodPost, "/api/auth/step-up", `{"password":"correct horse battery"}`, loginCookie, "10.1.2.3")
	if throttled.Code != http.StatusTooManyRequests || throttled.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 rate limit on step-up, got %d (%s)", throttled.Code, throttled.Body.String())
	}

	// Valid password from another IP refreshes the 1h window.
	okW := do(h, http.MethodPost, "/api/auth/step-up", `{"password":"correct horse battery"}`, loginCookie, "10.1.2.4")
	if okW.Code != http.StatusOK {
		t.Fatalf("valid POST /api/auth/step-up: %d %s", okW.Code, okW.Body.String())
	}
	_ = json.Unmarshal(okW.Body.Bytes(), &status)
	if !status.Active || status.ExpiresAt == "" {
		t.Fatalf("expected refreshed step-up window, got %s", okW.Body.String())
	}
}

func TestStepUpBypassForLocalSocketAndAuthNone(t *testing.T) {
	srv, h, now := newStepUpTestServer(t, "", "")
	cookie := setupAccount(t, srv.auth, h)
	*now = now.Add(61 * time.Minute)

	// Local Unix socket bypasses step-up even without a cookie.
	req := httptest.NewRequest(http.MethodGet, "/api/auth/step-up", nil)
	req = req.WithContext(withLocalSocket(req.Context()))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"active":true`) {
		t.Fatalf("local socket GET /api/auth/step-up = %d %s", rec.Code, rec.Body.String())
	}

	// Local socket can call privileged stackSave without step-up.
	saveReq := httptest.NewRequest(http.MethodPost, "/api/stacks/privcli/save", strings.NewReader(`{"compose":"services:\n  app:\n    image: alpine:latest\n    privileged: true\n"}`))
	saveReq.Header.Set("Content-Type", "application/json")
	saveReq = saveReq.WithContext(withLocalSocket(saveReq.Context()))
	saveRec := httptest.NewRecorder()
	h.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("local socket save = %d %s", saveRec.Code, saveRec.Body.String())
	}
	_ = cookie

	// FJORD_AUTH=none bypasses step-up.
	_, offH, _ := newStepUpTestServer(t, "none", "10.88.0.0/16")
	w := do(offH, http.MethodGet, "/api/auth/step-up", "", "", "10.88.0.5")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"active":true`) {
		t.Fatalf("auth=none GET /api/auth/step-up = %d %s", w.Code, w.Body.String())
	}
}

func TestStepUpEnforcementOnInstallSaveAndJailCreate(t *testing.T) {
	srv, h, now := newStepUpTestServer(t, "", "")
	cookie := setupAccount(t, srv.auth, h)
	enableStepUp(t, h, cookie)

	// Managed install with no elevated caps succeeds even when step-up expired.
	backdateStepUp(t, srv.auth, cookie, now.Add(-61*time.Minute))
	safeManifest := "services:\n  web:\n    image: ghcr.io/example/web:latest\nx-fjord:\n  web_port: \"80\"\n"
	safeBody, _ := json.Marshal(installRequest{Name: "safeapp", AppID: "web", Manifest: safeManifest, Start: ptrBool(false)})
	if w := do(h, http.MethodPost, "/api/apps/install", string(safeBody), cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("safe install with expired step-up: %d %s", w.Code, w.Body.String())
	}

	// Privileged install with expired step-up returns 403 step_up_required and writes nothing.
	privManifest := "services:\n  agent:\n    image: ghcr.io/example/agent:latest\n    privileged: true\nx-fjord:\n  web_port: \"80\"\n"
	privBody, _ := json.Marshal(installRequest{Name: "privapp", AppID: "agent", Manifest: privManifest, Start: ptrBool(false)})
	assertStepUpRequired(t, do(h, http.MethodPost, "/api/apps/install", string(privBody), cookie, ""))
	if _, err := srv.manager.Get("privapp"); err == nil {
		t.Fatal("privapp should not be saved when step-up failed")
	}

	// Confirm step-up and retry privileged install.
	if w := do(h, http.MethodPost, "/api/auth/step-up", `{"password":"correct horse battery"}`, cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("step-up refresh failed: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, "/api/apps/install", string(privBody), cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("privileged install after step-up: %d %s", w.Code, w.Body.String())
	}

	// Existing stack with privileged: true can edit .env without step-up even after expiry.
	backdateStepUp(t, srv.auth, cookie, now.Add(-61*time.Minute))
	cur, err := srv.manager.Get("privapp")
	if err != nil {
		t.Fatal(err)
	}
	envEdit, _ := json.Marshal(saveRequest{
		Compose:  cur.Compose,
		Env:      "TZ=UTC\n",
		BaseHash: composeHash(cur),
	})
	if w := do(h, http.MethodPost, "/api/stacks/privapp/save", string(envEdit), cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("env-only save on existing privileged stack failed: %d %s", w.Code, w.Body.String())
	}

	// Adding a NEW unmanaged bind mount requires step-up.
	cur, _ = srv.manager.Get("privapp")
	addMountReq, _ := json.Marshal(saveRequest{
		Compose:  cur.Compose + "    volumes:\n      - /etc:/host-etc:ro\n",
		Env:      cur.Env,
		BaseHash: composeHash(cur),
	})
	assertStepUpRequired(t, do(h, http.MethodPost, "/api/stacks/privapp/save", string(addMountReq), cookie, ""))

	// Confirm step-up, save succeeds.
	_ = do(h, http.MethodPost, "/api/auth/step-up", `{"password":"correct horse battery"}`, cookie, "")
	if w := do(h, http.MethodPost, "/api/stacks/privapp/save", string(addMountReq), cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("save adding mount after step-up: %d %s", w.Code, w.Body.String())
	}

	// Jail create with elevated option / host net / unmanaged mount requires step-up when expired.
	backdateStepUp(t, srv.auth, cookie, now.Add(-61*time.Minute))
	for _, body := range []string{
		`{"name":"j1","release":"alpine:3.21","allow":["allow.mlock"]}`,
		`{"name":"j2","release":"alpine:3.21","network":"host"}`,
		`{"name":"j3","release":"alpine:3.21","mounts":["/opt/unmanaged:/data"]}`,
	} {
		assertStepUpRequired(t, do(h, http.MethodPost, "/api/jails/create", body, cookie, ""))
	}
	// Jail create with no elevated caps succeeds even with expired step-up.
	if w := do(h, http.MethodPost, "/api/jails/create", `{"name":"jsafe","release":"alpine:3.21"}`, cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("safe jail create: %d %s", w.Code, w.Body.String())
	}
	// Refresh step-up and elevated jail create succeeds.
	_ = do(h, http.MethodPost, "/api/auth/step-up", `{"password":"correct horse battery"}`, cookie, "")
	if w := do(h, http.MethodPost, "/api/jails/create", `{"name":"jpriv","release":"alpine:3.21","allow":["allow.raw_sockets"]}`, cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("elevated jail create after step-up: %d %s", w.Code, w.Body.String())
	}
}

func TestStepUpBYOStackEnvBypassAndAdoptAndChoiceDirector(t *testing.T) {
	srv, h, now := newStepUpTestServer(t, "", "")
	cookie := setupAccount(t, srv.auth, h)
	enableStepUp(t, h, cookie)

	// Expired step-up rejects brand-new BYO stacks with host mount, privileged,
	// quoted/exported .env mount bypass, or YAML merge key bypass.
	backdateStepUp(t, srv.auth, cookie, now.Add(-61*time.Minute))
	cases := []struct {
		name string
		req  saveRequest
	}{
		{
			name: "byo-root",
			req: saveRequest{
				Compose: "services:\n  app:\n    image: alpine:latest\n    volumes:\n      - /:/host\n",
			},
		},
		{
			name: "byo-priv",
			req: saveRequest{
				Compose: "services:\n  app:\n    image: alpine:latest\n    privileged: true\n",
			},
		},
		{
			name: "byo-env-quoted",
			req: saveRequest{
				Compose: "services:\n  app:\n    image: alpine:latest\n    volumes:\n      - ${PWN}:/mnt\n",
				Env:     "PWN=\"/\"\n",
			},
		},
		{
			name: "byo-env-export",
			req: saveRequest{
				Compose: "services:\n  app:\n    image: alpine:latest\n    volumes:\n      - ${PWN}:/mnt\n",
				Env:     "export PWN=/etc\n",
			},
		},
		{
			name: "byo-merge-key",
			req: saveRequest{
				Compose: "x-pwn: &pwn\n  privileged: true\nservices:\n  app:\n    <<: *pwn\n    image: alpine:latest\n",
			},
		},
	}
	for _, tc := range cases {
		body, _ := json.Marshal(tc.req)
		assertStepUpRequired(t, do(h, http.MethodPost, "/api/stacks/"+tc.name+"/save", string(body), cookie, ""))
		if _, err := srv.manager.Get(tc.name); err == nil {
			t.Fatalf("%s should not be saved when step-up failed", tc.name)
		}
	}

	// Safe new BYO stack succeeds even with expired step-up.
	safeBody, _ := json.Marshal(saveRequest{
		Compose: "services:\n  app:\n    image: alpine:latest\n    volumes:\n      - ./data:/data\n",
	})
	if w := do(h, http.MethodPost, "/api/stacks/byosafe/save", string(safeBody), cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("safe BYO stack save failed: %d %s", w.Code, w.Body.String())
	}

	// Direct POST /api/auth/step-up with a revoked session returns 401, never 200.
	revokedCookie := cookieOf(t, do(h, http.MethodPost, "/api/auth/login", `{"user":"admin","password":"correct horse battery"}`, "", ""))
	sid := sessionID(revokedCookie)
	if err := srv.auth.store.endSessions([]string{sid}, ""); err != nil {
		t.Fatal(err)
	}
	directReq := httptest.NewRequest(http.MethodPost, "/api/auth/step-up", strings.NewReader(`{"password":"correct horse battery"}`))
	directReq.Header.Set("Content-Type", "application/json")
	directReq = directReq.WithContext(withAuthSession(directReq.Context(), sid))
	directRec := httptest.NewRecorder()
	srv.auth.handleStepUp(directRec, directReq)
	if directRec.Code != http.StatusUnauthorized {
		t.Fatalf("step-up for revoked sid = %d %s, want 401", directRec.Code, directRec.Body.String())
	}

	// POST /api/adopt refuses an unmanaged privileged container when step-up expired.
	srv.backends["podman"] = &fakeAdoptStepUpBackend{
		fakePersistentBackend: srv.backends["podman"].(*fakePersistentBackend),
		items: []engine.Unmanaged{
			{
				ID:    "cid-priv",
				Name:  "privbox",
				State: "running",
				Spec: &engine.AdoptSpec{
					Service: "privbox",
					Compose: "services:\n  privbox:\n    image: alpine:latest\n    privileged: true\n",
				},
			},
		},
	}
	assertStepUpRequired(t, do(h, http.MethodPost, "/api/adopt", `{"container":"privbox","engine":"podman","replace":false}`, cookie, ""))
	if _, err := srv.manager.Get("privbox"); err == nil {
		t.Fatal("privbox should not be adopted when step-up expired")
	}

	// AppJail choice adding allow.raw_sockets in director bundle requires step-up.
	srv.backends["appjail"] = srv.backends["podman"]
	choiceManifest := `
services:
  app:
    image: ghcr.io/example/app:latest
x-fjord:
  web_port: "80"
  choices:
    - id: mode
      label: Mode
      default: extra
      options:
        - id: extra
          label: Extra
          appjail:
            director: |
              services:
                app:
                  options:
                    - allow.raw_sockets
  appjail:
    director: |
      services:
        app:
          name: demo
`
	choiceBody, _ := json.Marshal(installRequest{
		Name:     "ajchoice",
		AppID:    "ajchoice",
		Engine:   "appjail",
		Manifest: choiceManifest,
		Choices:  map[string]string{"mode": "extra"},
		Start:    ptrBool(false),
	})
	assertStepUpRequired(t, do(h, http.MethodPost, "/api/apps/install", string(choiceBody), cookie, ""))
}

type fakeAdoptStepUpBackend struct {
	*fakePersistentBackend
	items []engine.Unmanaged
}

func (f *fakeAdoptStepUpBackend) UnmanagedContainers(_ context.Context, _ func(name, project string) bool) ([]engine.Unmanaged, error) {
	return f.items, nil
}

func (f *fakeAdoptStepUpBackend) RemoveContainer(_ context.Context, _ string) error {
	return nil
}

func ptrBool(v bool) *bool { return &v }

var _ = bytes.NewReader

func TestStepUpDisableStorageFolderSetsAndHostMutations(t *testing.T) {
	srv, h, now := newStepUpTestServer(t, "", "")
	cookie := setupAccount(t, srv.auth, h)
	enableStepUp(t, h, cookie)

	// Seed a persistent jail so package/service mutation handlers reach step-up.
	pj := &stack.Stack{Name: "devbox", Compose: "services:\n  devbox:\n    image: alpine:latest\n"}
	if err := srv.manager.Save(pj); err != nil {
		t.Fatal(err)
	}
	if err := srv.manager.SaveState("devbox", &stack.State{PersistentJail: true}); err != nil {
		t.Fatal(err)
	}

	backdateStepUp(t, srv.auth, cookie, now.Add(-61*time.Minute))

	// B1-1: Disabling RequireStepUp requires active step-up.
	assertStepUpRequired(t, do(h, http.MethodPut, "/api/auth/step-up", `{"enabled":false}`, cookie, ""))
	if !srv.auth.stepUpEnabled() {
		t.Fatal("RequireStepUp was disabled without step-up confirmation")
	}

	// B1-2: System directory prefixes & fjordRoot symlinks rejected before step-up.
	linkDir := filepath.Join(t.TempDir(), "escape")
	if err := symlinkForTest(srv.fjordRoot, linkDir); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"/etc", "/etc/ssh", "/var/run", "/usr/local/etc", linkDir} {
		w := do(h, http.MethodPost, "/api/settings/storage", `{"locations":["`+bad+`"]}`, cookie, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("storage POST %s = %d (%s), want 400", bad, w.Code, w.Body.String())
		}
		w2 := do(h, http.MethodPut, "/api/folder-sets", `{"sets":[{"name":"Bad","folders":["`+bad+`"]}]}`, cookie, "")
		if w2.Code != http.StatusBadRequest {
			t.Fatalf("folder-sets PUT %s = %d (%s), want 400", bad, w2.Code, w2.Body.String())
		}
	}
	// Adding new valid host paths to AppData or FolderSets requires step-up.
	assertStepUpRequired(t, do(h, http.MethodPost, "/api/settings/storage", `{"locations":["/containers"]}`, cookie, ""))
	assertStepUpRequired(t, do(h, http.MethodPut, "/api/folder-sets", `{"sets":[{"name":"Media","folders":["/mnt/media"]}]}`, cookie, ""))

	// B1-11: Persistent jail package/service & host mutation routes require step-up.
	for _, ep := range []struct {
		path string
		body string
	}{
		{"/api/stacks/devbox/packages", `{"install":["vim"]}`},
		{"/api/stacks/devbox/services", `{"service":"sshd","action":"start"}`},
		{"/api/setup/install", `{"id":"fdescfs"}`},
		{"/api/conditions/fix", `{"id":"fdescfs"}`},
		{"/api/engine/install", `{"name":"appjail"}`},
		{"/api/system/netavark/switch", `{"to":"netavark"}`},
		{"/api/volumes/smb-credentials", `{"server":"nas","user":"u","password":"p"}`},
	} {
		w := do(h, http.MethodPost, ep.path, ep.body, cookie, "")
		assertStepUpRequired(t, w)
	}

	// Confirm step-up; storage, folder-sets, and disabling RequireStepUp now succeed.
	if w := do(h, http.MethodPost, "/api/auth/step-up", `{"password":"correct horse battery"}`, cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("confirm step-up: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, "/api/settings/storage", `{"locations":["/containers"]}`, cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("storage POST after step-up: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPut, "/api/folder-sets", `{"sets":[{"name":"Media","folders":["/usr/home/alice/media"]}]}`, cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("folder-sets PUT /usr/home/alice/media after step-up: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPut, "/api/auth/step-up", `{"enabled":false}`, cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("disable step-up after confirm: %d %s", w.Code, w.Body.String())
	}
	if srv.auth.stepUpEnabled() {
		t.Fatal("RequireStepUp should now be disabled")
	}
}

func TestWSUpgraderEnforcesProxyTLSScheme(t *testing.T) {
	srv, _, _ := newStepUpTestServer(t, "", "10.0.0.0/8")
	up := srv.wsUpgrader()

	reqHTTP := httptest.NewRequest(http.MethodGet, "http://fjord.example/api/stacks/demo/exec", nil)
	reqHTTP.Host = "fjord.example"
	reqHTTP.RemoteAddr = "10.1.2.3:4567"
	reqHTTP.Header.Set("X-Forwarded-Proto", "https")
	reqHTTP.Header.Set("Origin", "http://fjord.example")
	if up.CheckOrigin(reqHTTP) {
		t.Fatal("wsUpgrader accepted http:// Origin over trusted X-Forwarded-Proto: https")
	}

	reqHTTPS := httptest.NewRequest(http.MethodGet, "http://fjord.example/api/stacks/demo/exec", nil)
	reqHTTPS.Host = "fjord.example"
	reqHTTPS.RemoteAddr = "10.1.2.3:4567"
	reqHTTPS.Header.Set("X-Forwarded-Proto", "https")
	reqHTTPS.Header.Set("Origin", "https://fjord.example")
	if !up.CheckOrigin(reqHTTPS) {
		t.Fatal("wsUpgrader rejected valid https:// Origin over trusted X-Forwarded-Proto: https")
	}
}
