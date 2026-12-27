package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

type pipeExecSession struct {
	outR      *io.PipeReader
	outW      *io.PipeWriter
	inCh      chan []byte
	resizes   chan [2]int
	closed    atomic.Bool
	closeOnce sync.Once
}

func newPipeExecSession() *pipeExecSession {
	pr, pw := io.Pipe()
	return &pipeExecSession{
		outR:    pr,
		outW:    pw,
		inCh:    make(chan []byte, 32),
		resizes: make(chan [2]int, 32),
	}
}

func (p *pipeExecSession) Read(b []byte) (int, error) { return p.outR.Read(b) }

func (p *pipeExecSession) Write(b []byte) (int, error) {
	cp := append([]byte(nil), b...)
	select {
	case p.inCh <- cp:
	default:
	}
	return len(b), nil
}

func (p *pipeExecSession) Resize(cols, rows int) error {
	select {
	case p.resizes <- [2]int{cols, rows}:
	default:
	}
	return nil
}

func (p *pipeExecSession) Close() error {
	p.closed.Store(true)
	p.closeOnce.Do(func() {
		_ = p.outW.Close()
		_ = p.outR.Close()
	})
	return nil
}

type pipeExecBackend struct {
	engine.Backend
	mu        sync.Mutex
	sessions  []*pipeExecSession
	deadlines []time.Time
}

func (b *pipeExecBackend) Status(context.Context, *stack.Stack) (engine.StackStatus, error) {
	return engine.StackStatus{
		State: "running",
		Containers: []engine.ContainerStatus{
			{Name: "box", Service: "box", State: "running"},
		},
	}, nil
}

func (b *pipeExecBackend) Exec(ctx context.Context, _ engine.ExecOptions) (engine.ExecSession, error) {
	s := newPipeExecSession()
	b.mu.Lock()
	b.sessions = append(b.sessions, s)
	if dl, ok := ctx.Deadline(); ok {
		b.deadlines = append(b.deadlines, dl)
	}
	b.mu.Unlock()
	return s, nil
}

func TestShellRingTrimsAtUTF8RuneBoundaries(t *testing.T) {
	r := newShellRing(10)
	// "a" (1B) + "🚀" (4B) + "🚀" (4B) + "🚀" (4B) = 13B -> trimming 3B lands
	// mid-first-emoji; trimUTF8Lead must advance to the next valid rune.
	r.Write([]byte("a🚀🚀🚀"))
	got := r.Bytes()
	if !utf8.Valid(got) {
		t.Fatalf("ring buffer returned invalid UTF-8: %x", got)
	}
	if string(got) != "🚀🚀" {
		t.Fatalf("ring buffer = %q, want %q", string(got), "🚀🚀")
	}

	// Verify DSR/DA/OSC terminal inquiry sequences are stripped from stored
	// scrollback so reconnecting never causes xterm.js to echo `;157R` into stdin.
	r2 := newShellRing(256)
	r2.Write([]byte("root@runtime:~ # \x1b[6n\x1b[?6n\x1b[c\x1b[>0c\x1b]11;?\x07ls\r\n"))
	if string(r2.Bytes()) != "root@runtime:~ # ls\r\n" {
		t.Fatalf("terminal queries were not stripped from scrollback: %q", string(r2.Bytes()))
	}
}

func TestPersistentShellSurvivesDisconnectReplaysScrollbackAndClosesCleanly(t *testing.T) {
	t.Cleanup(func() { closeShellsForStack("box") })

	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	if err := mgr.Save(&stack.Stack{
		Name:    "box",
		Compose: "services:\n  box:\n    image: busybox:latest\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("box", &stack.State{SchemaVersion: 1, Engine: "podman", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}

	execBe := &pipeExecBackend{Backend: engine.Unavailable("podman")}
	srv := &server{
		manager:   mgr,
		fjordRoot: root,
		hist:      history.New(root),
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": execBe},
		events:    newEventHub(),
		live:      newLiveStatus(),
	}
	mux := http.NewServeMux()
	srv.routes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dial := func(query string) *websocket.Conn {
		t.Helper()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/stacks/box/exec?" + query
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {ts.URL}})
		if err != nil {
			t.Fatalf("WS dial %s: %v", query, err)
		}
		return conn
	}

	// 1. First browser connection creates persistent shell #1.
	ws1 := dial("container=box&persist=1")
	mt, rawMeta, err := ws1.ReadMessage()
	if err != nil || mt != websocket.TextMessage {
		t.Fatalf("read meta1: mt=%d err=%v", mt, err)
	}
	var meta1 struct {
		Type       string `json:"type"`
		ID         string `json:"id"`
		Num        int    `json:"num"`
		Reattached bool   `json:"reattached"`
	}
	if err := json.Unmarshal(rawMeta, &meta1); err != nil || meta1.Type != "session" || meta1.ID == "" || meta1.Num != 1 || meta1.Reattached {
		t.Fatalf("unexpected meta1: %s (err=%v)", rawMeta, err)
	}

	execBe.mu.Lock()
	if len(execBe.sessions) != 1 {
		execBe.mu.Unlock()
		t.Fatalf("exec sessions = %d, want 1", len(execBe.sessions))
	}
	ps1 := execBe.sessions[0]
	execBe.mu.Unlock()

	_, _ = ps1.outW.Write([]byte("root@box:~# hello\r\n"))
	_, msg1, err := ws1.ReadMessage()
	if err != nil || string(msg1) != "root@box:~# hello\r\n" {
		t.Fatalf("msg1 = %q, err=%v", msg1, err)
	}

	// 2. Simulate page refresh / tab switch: close ws1; ps1 MUST stay open and
	// capture output produced while detached!
	_ = ws1.Close()
	time.Sleep(40 * time.Millisecond)
	if ps1.closed.Load() {
		t.Fatal("persistent shell closed when WebSocket disconnected")
	}
	_, _ = ps1.outW.Write([]byte("while-detached\r\n"))
	time.Sleep(20 * time.Millisecond)

	// 3. Reconnect without specifying id (e.g. fresh tab or another device):
	// must reattach to shell #1 and replay both lines!
	ws2 := dial("container=box&persist=1")
	defer ws2.Close()
	_, rawMeta2, err := ws2.ReadMessage()
	if err != nil {
		t.Fatalf("read meta2: %v", err)
	}
	var meta2 struct {
		ID         string `json:"id"`
		Num        int    `json:"num"`
		Reattached bool   `json:"reattached"`
	}
	if err := json.Unmarshal(rawMeta2, &meta2); err != nil || meta2.ID != meta1.ID || !meta2.Reattached {
		t.Fatalf("expected reattach to %s, got %s", meta1.ID, rawMeta2)
	}
	_, replay, err := ws2.ReadMessage()
	if err != nil || string(replay) != "root@box:~# hello\r\nwhile-detached\r\n" {
		t.Fatalf("replay = %q, err=%v", replay, err)
	}
	execBe.mu.Lock()
	countAfterReattach := len(execBe.sessions)
	execBe.mu.Unlock()
	if countAfterReattach != 1 {
		t.Fatalf("expected 1 backend ExecSession after reattach, got %d", countAfterReattach)
	}

	// 4. Spawn a second parallel shell (new=1), verify /shells lists 2, then
	// DELETE shell #2 via REST API and verify ws3 gets close code 4004 while #1 stays up.
	ws3 := dial("container=box&persist=1&new=1")
	defer ws3.Close()
	_, rawMeta3, err := ws3.ReadMessage()
	if err != nil {
		t.Fatalf("read meta3: %v", err)
	}
	var meta3 struct {
		ID  string `json:"id"`
		Num int    `json:"num"`
	}
	_ = json.Unmarshal(rawMeta3, &meta3)
	if meta3.Num != 2 || meta3.ID == meta1.ID {
		t.Fatalf("expected second shell num=2, got %s", rawMeta3)
	}

	listResp, err := http.Get(ts.URL + "/api/stacks/box/shells?container=box")
	if err != nil {
		t.Fatal(err)
	}
	var listPayload struct {
		Shells []persistentShellInfo `json:"shells"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listPayload)
	listResp.Body.Close()
	if len(listPayload.Shells) != 2 {
		t.Fatalf("listed shells = %+v, want 2", listPayload.Shells)
	}

	// Rename shell #1 and verify GET /shells returns the custom name, and empty clears it.
	patchReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/stacks/box/shells/"+meta1.ID, strings.NewReader(`{"name":"  build-logs  "}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := http.DefaultClient.Do(patchReq)
	if err != nil || patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH shell #1 name: status=%v err=%v", patchResp, err)
	}
	var renamed persistentShellInfo
	_ = json.NewDecoder(patchResp.Body).Decode(&renamed)
	patchResp.Body.Close()
	if renamed.Name != "build-logs" {
		t.Fatalf("renamed.Name = %q, want %q", renamed.Name, "build-logs")
	}
	clearReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/stacks/box/shells/"+meta1.ID, strings.NewReader(`{"name":"   "}`))
	clearReq.Header.Set("Content-Type", "application/json")
	clearResp, err := http.DefaultClient.Do(clearReq)
	if err != nil || clearResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH clear shell #1 name: status=%v err=%v", clearResp, err)
	}
	var cleared persistentShellInfo
	_ = json.NewDecoder(clearResp.Body).Decode(&cleared)
	clearResp.Body.Close()
	if cleared.Name != "" {
		t.Fatalf("cleared.Name = %q, want empty", cleared.Name)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/stacks/box/shells/"+meta3.ID, nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE shell #2: status=%v err=%v", delResp, err)
	}
	delResp.Body.Close()

	_, _, err = ws3.ReadMessage()
	ce, ok := err.(*websocket.CloseError)
	if !ok || ce.Code != closeShellClosed {
		t.Fatalf("ws3 close err = %v (type %T), want CloseError %d", err, err, closeShellClosed)
	}
	if ps1.closed.Load() {
		t.Fatal("closing shell #2 must not close shell #1")
	}

	// 5. Simulate user typing ^D / exit in shell #1 (EOF from container): ws2
	// must receive closeShellExited (4003), not loop reconnecting.
	_ = ps1.outW.Close()
	_, _, err = ws2.ReadMessage()
	ce2, ok := err.(*websocket.CloseError)
	if !ok || ce2.Code != closeShellExited {
		t.Fatalf("ws2 close err = %v, want CloseError %d", err, closeShellExited)
	}

	// 6. Respawning with new=1&name=work preserves the renamed tab label (and
	// enforces maxShellNameRunes), while omitting new=1 does not overwrite name.
	longName := strings.Repeat("w", maxShellNameRunes+10)
	ws4 := dial("container=box&persist=1&new=1&name=" + longName)
	defer ws4.Close()
	_, rawMeta4, err := ws4.ReadMessage()
	if err != nil {
		t.Fatalf("read meta4: %v", err)
	}
	var meta4 struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(rawMeta4, &meta4); err != nil {
		t.Fatalf("decode meta4: %v", err)
	}
	wantTrunc := strings.Repeat("w", maxShellNameRunes)
	if meta4.Name != wantTrunc {
		t.Fatalf("meta4.Name = %q (len=%d), want %q (len=%d)", meta4.Name, len(meta4.Name), wantTrunc, len(wantTrunc))
	}
	// Existing shell reattach without new=1 keeps its existing name even if ?name= is supplied.
	ws5 := dial("container=box&persist=1&id=" + meta4.ID + "&name=ignored")
	defer ws5.Close()
	_, rawMeta5, err := ws5.ReadMessage()
	if err != nil {
		t.Fatalf("read meta5: %v", err)
	}
	var meta5 struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(rawMeta5, &meta5); err != nil || meta5.ID != meta4.ID || meta5.Name != wantTrunc {
		t.Fatalf("reattach meta5 = %+v, want id=%s name=%q", meta5, meta4.ID, wantTrunc)
	}
}

func TestIdleDetachedPersistentShellReaperAndStackTeardown(t *testing.T) {
	t.Cleanup(func() { closeShellsForStack("idlebox") })

	s1 := newPipeExecSession()
	ps, reattached, err := pShells.acquire("idlebox", "idlebox", "", false, "", "", func(context.Context) (engine.ExecSession, error) {
		return s1, nil
	})
	if err != nil || reattached {
		t.Fatalf("acquire: err=%v reattached=%v", err, reattached)
	}

	// Fresh detached shell should NOT be reaped before TTL.
	pShells.reapExpired(time.Now().Add(time.Minute), detachedShellTTL)
	if s1.closed.Load() {
		t.Fatal("detached shell reaped before TTL")
	}

	// Past TTL while detached: must be reaped.
	pShells.reapExpired(time.Now().Add(detachedShellTTL+time.Minute), detachedShellTTL)
	if !s1.closed.Load() || len(pShells.list("idlebox", "")) != 0 {
		t.Fatalf("expired detached shell was not reaped (closed=%v)", s1.closed.Load())
	}
	_ = ps

	// Stack teardown closes active persistent shells immediately.
	s2 := newPipeExecSession()
	_, _, err = pShells.acquire("idlebox", "idlebox", "", false, "", "", func(context.Context) (engine.ExecSession, error) {
		return s2, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	closeShellsForStack("idlebox")
	if !s2.closed.Load() {
		t.Fatal("closeShellsForStack did not close persistent shell")
	}
}

func TestPendingShellTeardownWaitsForInFlightOpen(t *testing.T) {
	hub := &persistentShellHub{byID: map[string]*persistentShell{}, stopCh: make(chan struct{})}

	started := make(chan struct{})
	releaseOpen := make(chan struct{})
	sess := newPipeExecSession()
	var ctxCanceled atomic.Bool

	acquireDone := make(chan error, 1)
	go func() {
		_, _, err := hub.acquire("pendingstack", "box", "", false, "", "sess-1", func(ctx context.Context) (engine.ExecSession, error) {
			close(started)
			<-ctx.Done()
			ctxCanceled.Store(true)
			<-releaseOpen
			return sess, nil
		})
		acquireDone <- err
	}()

	<-started

	teardownDone := make(chan struct{})
	go func() {
		hub.closeForStack("pendingstack")
		close(teardownDone)
	}()

	// closeForStack must cancel openCtx and wait until acquire closes sess.
	select {
	case <-teardownDone:
		t.Fatal("closeForStack returned before in-flight openFn finished and closed sess")
	case <-time.After(60 * time.Millisecond):
	}
	if !ctxCanceled.Load() {
		t.Fatal("closeForStack did not cancel pending placeholder context")
	}

	close(releaseOpen)

	select {
	case <-teardownDone:
	case <-time.After(2 * time.Second):
		t.Fatal("closeForStack did not finish after openFn unblocked")
	}
	if !sess.closed.Load() {
		t.Fatal("sess was not closed before closeForStack returned")
	}
	if err := <-acquireDone; err == nil {
		t.Fatal("expected acquire error after teardown, got nil")
	}

	// Verify closeForSessions and closeAll also cancel and wait on pending placeholders.
	for _, tc := range []struct {
		name  string
		close func()
	}{
		{"closeForSessions", func() { hub.closeForSessions([]string{"sess-revoke"}) }},
		{"closeAll", func() { hub.closeAll() }},
	} {
		st := make(chan struct{})
		rel := make(chan struct{})
		s := newPipeExecSession()
		done := make(chan error, 1)
		go func() {
			_, _, err := hub.acquire("s-"+tc.name, "box", "", false, "", "sess-revoke", func(ctx context.Context) (engine.ExecSession, error) {
				close(st)
				<-ctx.Done()
				<-rel
				return s, nil
			})
			done <- err
		}()
		<-st
		td := make(chan struct{})
		go func() {
			tc.close()
			close(td)
		}()
		select {
		case <-td:
			t.Fatalf("%s returned before pending openFn closed sess", tc.name)
		case <-time.After(40 * time.Millisecond):
		}
		close(rel)
		select {
		case <-td:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not return after openFn unblocked", tc.name)
		}
		if !s.closed.Load() {
			t.Fatalf("%s returned before sess.Close completed", tc.name)
		}
		<-done
	}
}

func TestPersistentShellDeadWantIDReturnsExitedAndDoesNotHijack(t *testing.T) {
	t.Cleanup(func() { closeShellsForStack("box") })

	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	if err := mgr.Save(&stack.Stack{
		Name:    "box",
		Compose: "services:\n  box:\n    image: busybox:latest\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("box", &stack.State{SchemaVersion: 1, Engine: "podman", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}

	execBe := &pipeExecBackend{Backend: engine.Unavailable("podman")}
	srv := &server{
		manager:   mgr,
		fjordRoot: root,
		hist:      history.New(root),
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": execBe},
		events:    newEventHub(),
		live:      newLiveStatus(),
	}
	mux := http.NewServeMux()
	srv.routes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dial := func(query string) *websocket.Conn {
		t.Helper()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/stacks/box/exec?" + query
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {ts.URL}})
		if err != nil {
			t.Fatalf("WS dial %s: %v", query, err)
		}
		return conn
	}

	// Open Shell #1.
	ws1 := dial("container=box&persist=1")
	defer ws1.Close()
	_, rawMeta1, err := ws1.ReadMessage()
	if err != nil {
		t.Fatalf("read meta1: %v", err)
	}
	var meta1 struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rawMeta1, &meta1); err != nil || meta1.ID == "" {
		t.Fatalf("unexpected meta1: %s", rawMeta1)
	}

	// Verify startup handshake context carried a bounded deadline (~30s).
	execBe.mu.Lock()
	if len(execBe.deadlines) != 1 {
		execBe.mu.Unlock()
		t.Fatalf("expected 1 startup deadline recorded, got %d", len(execBe.deadlines))
	}
	rem := time.Until(execBe.deadlines[0])
	execBe.mu.Unlock()
	if rem <= 0 || rem > shellStartTimeout+time.Second {
		t.Fatalf("startup deadline remaining = %v, want (0, %v]", rem, shellStartTimeout)
	}

	// Reconnecting with a missing/exited id MUST close with 4003 instead of
	// hijacking Shell #1 or spawning a second shell.
	wsDead := dial("container=box&persist=1&id=deadbeef1234")
	defer wsDead.Close()
	_, _, err = wsDead.ReadMessage()
	ce, ok := err.(*websocket.CloseError)
	if !ok || ce.Code != closeShellExited {
		t.Fatalf("dead wantID close err = %v (type %T), want CloseError %d", err, err, closeShellExited)
	}

	execBe.mu.Lock()
	sessCount := len(execBe.sessions)
	execBe.mu.Unlock()
	if sessCount != 1 {
		t.Fatalf("exec sessions = %d, want 1 (must not spawn a new shell on dead wantID)", sessCount)
	}

	// Direct hub check for typed errShellExited.
	_, _, err = pShells.acquire("box", "box", "deadbeef1234", false, "", "", func(context.Context) (engine.ExecSession, error) {
		t.Fatal("openFn must not be called for dead wantID")
		return nil, nil
	})
	if !errors.Is(err, errShellExited) {
		t.Fatalf("acquire(dead wantID) err = %v, want errShellExited", err)
	}
}

func TestPersistentShellConcurrentInitialConnectsDeduplicate(t *testing.T) {
	hub := &persistentShellHub{byID: map[string]*persistentShell{}, stopCh: make(chan struct{})}
	defer hub.closeForStack("dedup")

	openStarted := make(chan struct{})
	releaseOpen := make(chan struct{})
	var openCalls atomic.Int32
	sess := newPipeExecSession()

	type res struct {
		ps         *persistentShell
		reattached bool
		err        error
	}
	ch1 := make(chan res, 1)
	ch2 := make(chan res, 1)

	go func() {
		ps, re, err := hub.acquire("dedup", "box", "", false, "", "", func(context.Context) (engine.ExecSession, error) {
			openCalls.Add(1)
			close(openStarted)
			<-releaseOpen
			return sess, nil
		})
		ch1 <- res{ps, re, err}
	}()

	<-openStarted

	go func() {
		ps, re, err := hub.acquire("dedup", "box", "", false, "", "", func(context.Context) (engine.ExecSession, error) {
			openCalls.Add(1)
			return newPipeExecSession(), nil
		})
		ch2 <- res{ps, re, err}
	}()

	// Give caller 2 time to block on placeholder.ready.
	time.Sleep(40 * time.Millisecond)
	close(releaseOpen)

	r1 := <-ch1
	r2 := <-ch2
	if r1.err != nil || r2.err != nil {
		t.Fatalf("concurrent acquire errors: r1=%v r2=%v", r1.err, r2.err)
	}
	if openCalls.Load() != 1 {
		t.Fatalf("openFn called %d times, want 1", openCalls.Load())
	}
	if r1.ps != r2.ps || r1.ps.num != 1 {
		t.Fatalf("expected both callers to share shell #1, got %+v and %+v", r1.ps, r2.ps)
	}
	if r1.reattached || !r2.reattached {
		t.Fatalf("expected r1.reattached=false and r2.reattached=true, got %v and %v", r1.reattached, r2.reattached)
	}
}
