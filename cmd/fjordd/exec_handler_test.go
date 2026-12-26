package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestNoShellOutputIsTheRuntimeRefusingToStart(t *testing.T) {
	crun := []byte("Error: crun: executable file `/bin/sh` not found: No such file or directory: OCI runtime attempted to invoke a command that was not found\r\n")
	if !noShellOutput(crun, int64(len(crun)), 300*time.Millisecond) {
		t.Fatal("crun's refusal should read as no shell")
	}
	// A shell that ran, and in which someone typed a command that is missing.
	typed := []byte("/ # foo\r\nsh: foo: not found\r\n/ # exit\r\n")
	if noShellOutput(typed, int64(len(typed)), 40*time.Second) {
		t.Fatal("a shell that ran for a while is not a missing shell")
	}
	if noShellOutput(typed, int64(len(typed)), time.Second) {
		t.Fatal("'not found' without 'executable' or /bin/sh is the shell talking")
	}
	if noShellOutput(crun, 100000, time.Second) {
		t.Fatal("a session that produced real output ran a shell")
	}
}

func TestExecStepUpEnforcementAndHistoryLogging(t *testing.T) {
	t.Cleanup(func() { closeShellsForStack("execbox") })

	root := t.TempDir()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	g, err := newAuthGate(root, ":3567", "", "")
	if err != nil {
		t.Fatal(err)
	}
	g.store.now = func() time.Time { return now }
	g.limit.now = func() time.Time { return now }

	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	if err := mgr.Save(&stack.Stack{
		Name:    "execbox",
		Compose: "services:\n  box:\n    image: busybox:latest\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("execbox", &stack.State{SchemaVersion: 1, Engine: "podman", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}

	execBe := &pipeExecBackend{Backend: engine.Unavailable("podman")}
	srv := &server{
		manager:   mgr,
		fjordRoot: root,
		hist:      history.New(root),
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": execBe},
		auth:      g,
		events:    newEventHub(),
		live:      newLiveStatus(),
	}
	mux := http.NewServeMux()
	g.routes(mux)
	srv.routes(mux)
	h := g.wrap(mux)

	cookie := setupAccount(t, g, h)
	enableStepUp(t, h, cookie)
	backdateStepUp(t, g, cookie, now.Add(-61*time.Minute))

	// Expired step-up rejects GET /api/stacks/<name>/exec with 403 step_up_required BEFORE WS upgrade.
	assertStepUpRequired(t, do(h, http.MethodGet, "/api/stacks/execbox/exec?container=box&persist=1", "", cookie, "192.168.10.25"))
	assertStepUpRequired(t, do(h, http.MethodDelete, "/api/stacks/execbox/shells/abc", "", cookie, "192.168.10.25"))
	execBe.mu.Lock()
	if len(execBe.sessions) != 0 {
		execBe.mu.Unlock()
		t.Fatalf("Exec should not be called when step-up fails")
	}
	execBe.mu.Unlock()

	// Refresh step-up and spin up an HTTP test server for WebSocket dialing.
	if w := do(h, http.MethodPost, "/api/auth/step-up", `{"password":"correct horse battery"}`, cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("step-up refresh: %d %s", w.Code, w.Body.String())
	}
	ts := httptest.NewServer(h)
	defer ts.Close()

	dial := func(query string) *websocket.Conn {
		t.Helper()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/stacks/execbox/exec?" + query
		hdr := http.Header{
			"Origin": {ts.URL},
			"Cookie": {sessionCookie + "=" + cookie},
		}
		conn, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
		if err != nil {
			t.Fatalf("WS dial %s: %v (resp=%v)", query, err, resp)
		}
		return conn
	}

	// 1. First persistent shell spawn records 1 history.Exec entry.
	ws1 := dial("container=box&persist=1")
	_, rawMeta1, err := ws1.ReadMessage()
	if err != nil {
		t.Fatalf("meta1: %v", err)
	}
	var meta1 struct {
		ID         string `json:"id"`
		Reattached bool   `json:"reattached"`
	}
	_ = json.Unmarshal(rawMeta1, &meta1)
	if meta1.Reattached {
		t.Fatal("first shell should not be marked reattached")
	}
	// Send terminal I/O and verify it is never logged in History.
	_ = ws1.WriteMessage(websocket.TextMessage, []byte("0secret-password-input\n"))
	_ = ws1.Close()
	time.Sleep(30 * time.Millisecond)

	// 2. Reattach to the existing persistent shell must NOT add a duplicate History entry.
	ws2 := dial("container=box&persist=1")
	_, rawMeta2, err := ws2.ReadMessage()
	if err != nil {
		t.Fatalf("meta2: %v", err)
	}
	var meta2 struct {
		ID         string `json:"id"`
		Reattached bool   `json:"reattached"`
	}
	_ = json.Unmarshal(rawMeta2, &meta2)
	if !meta2.Reattached || meta2.ID != meta1.ID {
		t.Fatalf("expected reattach to %s, got %s", meta1.ID, rawMeta2)
	}
	_ = ws2.Close()

	entries := srv.hist.Stack("execbox", 20)
	if len(entries) != 1 {
		t.Fatalf("expected 1 history.Exec entry after spawn + reattach, got %d: %+v", len(entries), entries)
	}
	e := entries[0]
	if e.Action != history.Exec || e.Trigger != history.ByYou || e.Result != history.OK {
		t.Fatalf("unexpected exec entry: %+v", e)
	}
	if !strings.Contains(e.Message, "box") || !strings.Contains(e.Message, "127.0.0.1") {
		t.Fatalf("expected container and remote addr in message, got %q", e.Message)
	}
	if strings.Contains(e.Message, "secret-password-input") || strings.Contains(e.Excerpt, "secret-password-input") {
		t.Fatalf("terminal input leaked into history: %+v", e)
	}

	// 3. Explicit new=1 spawns a second shell and records a second entry.
	ws3 := dial("container=box&persist=1&new=1")
	_, _, err = ws3.ReadMessage()
	if err != nil {
		t.Fatalf("meta3: %v", err)
	}
	_ = ws3.Close()
	if entries = srv.hist.Stack("execbox", 20); len(entries) != 2 {
		t.Fatalf("expected 2 history entries after new=1, got %d", len(entries))
	}

	// 4. Legacy non-persistent shell spawn records a third entry.
	ws4 := dial("container=box")
	_ = ws4.Close()
	time.Sleep(30 * time.Millisecond)
	if entries = srv.hist.Stack("execbox", 20); len(entries) != 3 {
		t.Fatalf("expected 3 history entries after legacy exec, got %d", len(entries))
	}

	// 5. Local socket exec bypasses step-up even with expired StepUpAt and records Trigger=ByCLI.
	backdateStepUp(t, g, cookie, now.Add(-61*time.Minute))
	srv.recordExecHistory("execbox", "box", "box", httptest.NewRequest(http.MethodGet, "/api/stacks/execbox/exec", nil).WithContext(withLocalSocket(t.Context())))
	entries = srv.hist.Stack("execbox", 20)
	if entries[0].Trigger != history.ByCLI || entries[0].Message != "box" {
		t.Fatalf("CLI exec entry = %+v, want Trigger=cli Message=box", entries[0])
	}
}
