package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

type fakeExecSession struct {
	closeOnce sync.Once
	closedCh  chan struct{}
	closed    atomic.Bool
}

func newFakeExecSession() *fakeExecSession {
	return &fakeExecSession{closedCh: make(chan struct{})}
}

func (f *fakeExecSession) Read(p []byte) (int, error) {
	<-f.closedCh
	return 0, io.EOF
}

func (f *fakeExecSession) Write(p []byte) (int, error) { return len(p), nil }

func (f *fakeExecSession) Resize(cols, rows int) error { return nil }

func (f *fakeExecSession) Close() error {
	f.closed.Store(true)
	f.closeOnce.Do(func() { close(f.closedCh) })
	return nil
}

type fakeExecBackend struct {
	engine.Backend
	mu       sync.Mutex
	sessions []*fakeExecSession
	started  chan *fakeExecSession
}

func (b *fakeExecBackend) Status(context.Context, *stack.Stack) (engine.StackStatus, error) {
	return engine.StackStatus{
		State: "running",
		Containers: []engine.ContainerStatus{
			{Name: "box-app-1", Service: "app", State: "running"},
		},
	}, nil
}

func (b *fakeExecBackend) Exec(context.Context, engine.ExecOptions) (engine.ExecSession, error) {
	sess := newFakeExecSession()
	b.mu.Lock()
	b.sessions = append(b.sessions, sess)
	b.mu.Unlock()
	if b.started != nil {
		b.started <- sess
	}
	return sess, nil
}

func openSSE(t *testing.T, baseURL, cookie string) (*http.Response, <-chan error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("GET /api/events status = %d", resp.StatusCode)
	}
	r := bufio.NewReader(resp.Body)
	line, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, ": connected") {
		resp.Body.Close()
		t.Fatalf("SSE handshake line=%q err=%v", line, err)
	}
	eofCh := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, r)
		eofCh <- err
	}()
	return resp, eofCh
}

func openExecWS(t *testing.T, baseURL, cookie string) (*websocket.Conn, <-chan error) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/stacks/box/exec?container=box-app-1"
	hdr := http.Header{
		"Origin": {baseURL},
		"Cookie": {sessionCookie + "=" + cookie},
	}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("WS dial failed (status %d): %v", code, err)
	}
	closedCh := make(chan error, 1)
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				closedCh <- err
				return
			}
		}
	}()
	return conn, closedCh
}

func TestSessionRevocationAndPasswordChangeCloseShellsAndSSE(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	if err := mgr.Save(&stack.Stack{
		Name:    "box",
		Compose: "services:\n  app:\n    image: busybox:latest\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("box", &stack.State{SchemaVersion: 1, Engine: "podman", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}

	gate, err := newAuthGate(root, "127.0.0.1:0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	execBe := &fakeExecBackend{
		Backend: engine.Unavailable("podman"),
		started: make(chan *fakeExecSession, 4),
	}
	srv := &server{
		manager:   mgr,
		fjordRoot: root,
		hist:      history.New(root),
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": execBe},
		events:    newEventHub(),
		auth:      gate,
		live:      newLiveStatus(),
	}
	gate.store.onRevoke = func(ids []string) {
		closeShellsForSessions(ids)
		srv.events.closeSessions(ids)
	}

	mux := http.NewServeMux()
	srv.routes(mux)
	gate.routes(mux)
	ts := httptest.NewServer(gate.wrap(mux))
	defer ts.Close()

	// Create account -> sessionA (setup) and sign in sessionB.
	setupCode, err := gate.store.ensureSetupCode()
	if err != nil {
		t.Fatal(err)
	}
	apiReq := func(method, path, body, cookie string) *http.Response {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", ts.URL)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}
	extractCookie := func(resp *http.Response) string {
		t.Helper()
		defer resp.Body.Close()
		for _, c := range resp.Cookies() {
			if c.Name == sessionCookie {
				return c.Value
			}
		}
		t.Fatalf("missing session cookie on status %d", resp.StatusCode)
		return ""
	}

	setupResp := apiReq(http.MethodPost, "/api/auth/setup", `{"code":"`+setupCode+`","user":"admin","password":"initial-password-1"}`, "")
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("setup status = %d", setupResp.StatusCode)
	}
	sessionA := extractCookie(setupResp)

	loginResp := apiReq(http.MethodPost, "/api/auth/login", `{"user":"admin","password":"initial-password-1"}`, "")
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d", loginResp.StatusCode)
	}
	sessionB := extractCookie(loginResp)

	// Find sessionA's short ID from sessionB's account view.
	acctResp := apiReq(http.MethodGet, "/api/auth/account", "", sessionB)
	var acct struct {
		Sessions []sessionInfo `json:"sessions"`
	}
	if err := json.NewDecoder(acctResp.Body).Decode(&acct); err != nil {
		t.Fatal(err)
	}
	acctResp.Body.Close()
	var shortA string
	for _, s := range acct.Sessions {
		if !s.Current {
			shortA = s.ID
		}
	}
	if shortA == "" {
		t.Fatalf("could not find sessionA in account list: %+v", acct.Sessions)
	}

	// Open SSE and WS /exec on sessionA, plus an SSE stream on sessionB.
	sseA, sseAErr := openSSE(t, ts.URL, sessionA)
	defer sseA.Body.Close()
	sseB, sseBErr := openSSE(t, ts.URL, sessionB)
	defer sseB.Body.Close()

	wsA, wsAErr := openExecWS(t, ts.URL, sessionA)
	defer wsA.Close()
	sessA := <-execBe.started

	// Revoke sessionA from sessionB via DELETE /api/auth/sessions/<shortA>.
	delResp := apiReq(http.MethodDelete, "/api/auth/sessions/"+shortA, "", sessionB)
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE session = %d, want 204", delResp.StatusCode)
	}

	select {
	case <-sseAErr:
	case <-time.After(time.Second):
		t.Fatal("sessionA SSE stream was not closed within 1s after session revocation")
	}
	select {
	case <-wsAErr:
	case <-time.After(time.Second):
		t.Fatal("sessionA WebSocket was not closed within 1s after session revocation")
	}
	select {
	case <-sessA.closedCh:
	case <-time.After(time.Second):
		t.Fatal("sessionA ExecSession.Close() was not called within 1s after session revocation")
	}
	select {
	case err := <-sseBErr:
		t.Fatalf("sessionB SSE stream closed unexpectedly: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Now sign in sessionA2, open SSE + WS, and change password from sessionB.
	login2Resp := apiReq(http.MethodPost, "/api/auth/login", `{"user":"admin","password":"initial-password-1"}`, "")
	if login2Resp.StatusCode != http.StatusOK {
		t.Fatalf("login2 status = %d", login2Resp.StatusCode)
	}
	sessionA2 := extractCookie(login2Resp)

	sseA2, sseA2Err := openSSE(t, ts.URL, sessionA2)
	defer sseA2.Body.Close()
	wsA2, wsA2Err := openExecWS(t, ts.URL, sessionA2)
	defer wsA2.Close()
	sessA2 := <-execBe.started

	pwResp := apiReq(http.MethodPost, "/api/auth/password", `{"current":"initial-password-1","password":"updated-password-2"}`, sessionB)
	pwResp.Body.Close()
	if pwResp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /api/auth/password = %d, want 204", pwResp.StatusCode)
	}

	select {
	case <-sseA2Err:
	case <-time.After(time.Second):
		t.Fatal("sessionA2 SSE stream was not closed within 1s after password change")
	}
	select {
	case <-wsA2Err:
	case <-time.After(time.Second):
		t.Fatal("sessionA2 WebSocket was not closed within 1s after password change")
	}
	select {
	case <-sessA2.closedCh:
	case <-time.After(time.Second):
		t.Fatal("sessionA2 ExecSession.Close() was not called within 1s after password change")
	}
	select {
	case err := <-sseBErr:
		t.Fatalf("sessionB SSE stream closed unexpectedly after password change: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}
