package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

// wsUpgrader upgrades the interactive-shell endpoint to a WebSocket. Only the
// UI served by this daemon may open one: a page on any other site could
// otherwise get a root shell in a container (see security.go). Uses s.overTLS
// so reverse-proxied HTTPS rejects http:// Origin downgrades.
func (s *server) wsUpgrader() *websocket.Upgrader {
	return &websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			overTLS := r.TLS != nil
			if s != nil {
				overTLS = s.overTLS(r)
			}
			return sameOriginForTLS(r, overTLS, true)
		},
	}
}

// stackExec serves GET /api/stacks/<name>/exec?container=<c>: an interactive
// shell over a WebSocket. The bridge is engine-agnostic -- it shuttles bytes
// between the socket and an engine.ExecSession, whatever runtime created it.
// Client framing: first byte '0' = input keystrokes, '1' = resize JSON
// {Cols,Rows}.
func (s *server) stackExec(w http.ResponseWriter, r *http.Request, name string) {
	if !s.requireStepUp(w, r) {
		return
	}
	container := r.URL.Query().Get("container")
	if container == "" {
		http.Error(w, "container required", 400)
		return
	}
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}
	// The stack in the path did not bound the container in the query: any
	// jail on the host could be named here and got a root shell. The UI only
	// ever offers names from Status, so that is the list to hold it to.
	status, err := s.backendFor(st).Status(r.Context(), st)
	if err != nil {
		http.Error(w, "cannot list this stack's containers", 500)
		return
	}
	svc := ""
	ok := false
	for _, c := range status.Containers {
		if c.Name == container {
			ok = true
			svc = c.Service
			break
		}
	}
	if !ok {
		http.Error(w, "no container "+container+" in stack "+name, 403)
		return
	}
	if r.URL.Query().Get("persist") == "1" {
		s.stackExecPersistent(w, r, name, container, svc, st)
		return
	}
	conn, err := s.wsUpgrader().Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade already wrote the error
	}
	defer conn.Close()
	startCtx, startCancel := context.WithTimeout(context.Background(), shellStartTimeout)
	sess, err := s.backendFor(st).Exec(startCtx, engine.ExecOptions{Container: container})
	startCancel()
	if err != nil {
		conn.WriteMessage(websocket.TextMessage, []byte("exec failed: "+err.Error()+"\r\n"))
		// podman's API service older than podman: no shell will open until
		// it restarts. Said once with a close code the page acts on (a
		// Restart button), instead of eight reconnects printing the same.
		if detail := staleService(r.Context(), err); detail != "" {
			s.triggerConditions()
			conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(closeStaleService, trimReason(detail)))
			return
		}
		conn.WriteMessage(websocket.TextMessage, []byte(execHint(r.Context(), err)))
		return
	}
	s.recordExecHistory(name, container, svc, r)
	defer sess.Close()
	sid := authSessionFromContext(r.Context())
	defer trackStackShellSession(sess, name, sid, func() { _ = conn.Close() })()
	if sid != "" && s.auth != nil && !s.auth.hasSession(sid) {
		return
	}
	done := make(chan struct{})
	defer close(done)
	if sid != "" && s.auth != nil {
		go func() {
			t := time.NewTicker(15 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					if !s.auth.hasSession(sid) {
						_ = conn.Close()
						_ = sess.Close()
						return
					}
				}
			}
		}()
	}

	// container output -> browser, decoupled through a bounded queue. The
	// podman exec stream EOFs after ~256KB if its reader stalls (no patience
	// for backpressure -- measured), so the drain goroutine ALWAYS reads at
	// full speed; when the browser can't keep up the overflow is dropped with
	// an inline notice. A terminal is a lossy display; killing the session
	// because rendering lagged is the one wrong answer.
	outq := make(chan []byte, 256) // ~2MB of 8KB chunks
	var droppedBytes int64
	// Set when the shell never ran (the image has no /bin/sh): the browser
	// gets told once and stops reconnecting, instead of looping on the
	// runtime's "executable file not found".
	var noShell atomic.Bool

	// drain podman -> queue
	go func() {
		defer close(outq)
		var total int64
		var head []byte
		started := time.Now()
		buf := make([]byte, 8192)
		for {
			n, err := sess.Read(buf)
			if n > 0 {
				total += int64(n)
				if len(head) < noShellHead {
					head = append(head, buf[:min(n, noShellHead-len(head))]...)
				}
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				select {
				case outq <- chunk:
				default:
					atomic.AddInt64(&droppedBytes, int64(n))
				}
			}
			if err != nil {
				log.Printf("exec %s: session ended after %d bytes: %v", container, total, err)
				noShell.Store(noShellOutput(head, total, time.Since(started)))
				return
			}
		}
	}()

	// queue -> browser
	go func() {
		defer conn.Close()
		defer sess.Close()
		defer func() {
			if !noShell.Load() {
				return
			}
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			conn.WriteMessage(websocket.TextMessage, []byte("\r\nThis image has no shell, so there is nothing to open here.\r\n"))
			conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(closeNoShell, "no shell"))
		}()
		for chunk := range outq {
			conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
			if err := conn.WriteMessage(websocket.BinaryMessage, chunk); err != nil {
				return
			}
			if len(outq) == 0 {
				if d := atomic.SwapInt64(&droppedBytes, 0); d > 0 {
					notice := fmt.Sprintf("\r\n\x1b[33m[fjord: output too fast to stream -- %.1f MB skipped]\x1b[0m\r\n", float64(d)/1048576)
					conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
					if err := conn.WriteMessage(websocket.BinaryMessage, []byte(notice)); err != nil {
						return
					}
				}
			}
		}
	}()

	// browser input -> container
	conn.SetReadLimit(64 << 10)
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if len(data) == 0 {
			continue
		}
		switch data[0] {
		case '0':
			sess.Write(data[1:])
		case '1':
			var rs struct{ Cols, Rows int }
			if json.Unmarshal(data[1:], &rs) == nil {
				sess.Resize(rs.Cols, rs.Rows)
			}
		}
	}
}

// stackShellsGet lists active daemon-held persistent shells for a stack
// (optionally filtered by ?container=<c>).
func (s *server) stackShellsGet(w http.ResponseWriter, r *http.Request, name string) {
	if _, err := s.manager.Get(name); err != nil {
		http.Error(w, "Stack not found", http.StatusNotFound)
		return
	}
	container := strings.TrimSpace(r.URL.Query().Get("container"))
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"shells": pShells.list(name, container),
	})
}

// stackShellsDelete closes and reaps one daemon-held persistent shell.
func (s *server) stackShellsDelete(w http.ResponseWriter, r *http.Request, name, id string) {
	if !s.requireStepUp(w, r) {
		return
	}
	if _, err := s.manager.Get(name); err != nil {
		http.Error(w, "Stack not found", http.StatusNotFound)
		return
	}
	if id == "" {
		id = strings.TrimSpace(r.URL.Query().Get("id"))
	}
	if id == "" {
		http.Error(w, "shell id required", http.StatusBadRequest)
		return
	}
	if !pShells.closeByID(name, id) {
		http.Error(w, "shell not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// stackShellsPatch sets or clears the custom label of one persistent shell.
func (s *server) stackShellsPatch(w http.ResponseWriter, r *http.Request, name, id string) {
	if _, err := s.manager.Get(name); err != nil {
		http.Error(w, "Stack not found", http.StatusNotFound)
		return
	}
	if id == "" {
		http.Error(w, "shell id required", http.StatusBadRequest)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	info, ok := pShells.renameByID(name, id, req.Name)
	if !ok {
		http.Error(w, "shell not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(info)
}

func (s *server) stackExecPersistent(w http.ResponseWriter, r *http.Request, name, container, service string, st *stack.Stack) {
	conn, err := s.wsUpgrader().Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	sid := authSessionFromContext(r.Context())
	if sid != "" && s.auth != nil && !s.auth.hasSession(sid) {
		return
	}

	q := r.URL.Query()
	wantID := strings.TrimSpace(q.Get("id"))
	forceNew := q.Get("new") == "1"
	initialName := ""
	if forceNew {
		initialName = cleanShellName(q.Get("name"))
	}

	ps, reattached, err := pShells.acquire(name, container, wantID, forceNew, initialName, sid, func(ctx context.Context) (engine.ExecSession, error) {
		startCtx, startCancel := context.WithTimeout(ctx, shellStartTimeout)
		defer startCancel()
		return s.backendFor(st).Exec(startCtx, engine.ExecOptions{Container: container})
	})
	if err != nil {
		if errors.Is(err, errShellExited) {
			conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(closeShellExited, "shell exited"))
			return
		}
		conn.WriteMessage(websocket.TextMessage, []byte("exec failed: "+err.Error()+"\r\n"))
		if detail := staleService(r.Context(), err); detail != "" {
			s.triggerConditions()
			conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(closeStaleService, trimReason(detail)))
			return
		}
		conn.WriteMessage(websocket.TextMessage, []byte(execHint(r.Context(), err)))
		return
	}
	if !reattached {
		s.recordExecHistory(name, container, service, r)
	}

	replay, sub, ok := ps.subscribe(sid, func() { _ = conn.Close() })
	if !ok {
		conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(closeShellExited, "shell exited"))
		return
	}
	if sid != "" && s.auth != nil && !s.auth.hasSession(sid) {
		ps.unsubscribe(sub)
		return
	}
	var clientDisconnected atomic.Bool
	defer func() {
		clientDisconnected.Store(true)
		ps.unsubscribe(sub)
	}()

	done := make(chan struct{})
	defer close(done)
	if sid != "" && s.auth != nil {
		go func() {
			t := time.NewTicker(15 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					if !s.auth.hasSession(sid) {
						_ = conn.Close()
						return
					}
				}
			}
		}()
	}

	go func() {
		defer conn.Close()
		meta, _ := json.Marshal(struct {
			Type       string `json:"type"`
			ID         string `json:"id"`
			Num        int    `json:"num"`
			Name       string `json:"name,omitempty"`
			Reattached bool   `json:"reattached"`
		}{
			Type:       "session",
			ID:         ps.id,
			Num:        ps.num,
			Name:       ps.getName(),
			Reattached: reattached,
		})
		conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if err := conn.WriteMessage(websocket.TextMessage, meta); err != nil {
			return
		}
		if len(replay) > 0 {
			conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if err := conn.WriteMessage(websocket.BinaryMessage, replay); err != nil {
				return
			}
		}
		for chunk := range sub.ch {
			conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
			if err := conn.WriteMessage(websocket.BinaryMessage, chunk); err != nil {
				return
			}
			if len(sub.ch) == 0 {
				if d := sub.dropped.Swap(0); d > 0 {
					notice := fmt.Sprintf("\r\n\x1b[33m[fjord: output too fast to stream -- %.1f MB skipped]\x1b[0m\r\n", float64(d)/1048576)
					conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
					if err := conn.WriteMessage(websocket.BinaryMessage, []byte(notice)); err != nil {
						return
					}
				}
			}
		}
		if clientDisconnected.Load() {
			return
		}
		explicit, noShell := ps.exitStatus()
		conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		switch {
		case noShell:
			conn.WriteMessage(websocket.TextMessage, []byte("\r\nThis image has no shell, so there is nothing to open here.\r\n"))
			conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(closeNoShell, "no shell"))
		case explicit:
			conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(closeShellClosed, "shell closed"))
		default:
			conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(closeShellExited, "shell exited"))
		}
	}()

	firstResize := reattached
	conn.SetReadLimit(64 << 10)
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if len(data) == 0 {
			continue
		}
		switch data[0] {
		case '0':
			_ = ps.writeInput(data[1:])
		case '1':
			var rs struct{ Cols, Rows int }
			if json.Unmarshal(data[1:], &rs) == nil {
				ps.resize(rs.Cols, rs.Rows, firstResize)
				firstResize = false
			}
		}
	}
}

// closeNoShell is the WebSocket close code (app range) for a shell that
// cannot exist; the browser does not reconnect on it. closeStaleService:
// podman's API service predates its binaries; the reason carries the
// doctor's detail and the page offers the restart.
const closeNoShell = 4001
const closeStaleService = 4002

// staleService is the doctor's detail when an exec failed because podman's
// API service is older than podman, else "".
func staleService(ctx context.Context, err error) string {
	if !strings.Contains(err.Error(), "no such file or directory") {
		return ""
	}
	r, ok := doctor.RunOne(ctx, doctor.Config{Engines: []string{"podman"}}, "podman-stale")
	if !ok || r.Status != doctor.Warn {
		return ""
	}
	return r.Detail
}

// trimReason keeps a close reason inside the 123 bytes the protocol allows.
func trimReason(s string) string {
	if len(s) > 120 {
		return s[:117] + "..."
	}
	return s
}

// noShellHead is how much of a session's first output is kept to tell a
// shell that never started from one that ran and ended.
const noShellHead = 512

// noShellOutput says whether an exec session was the runtime refusing to
// start the shell at all: the image has no /bin/sh (scratch images such as
// traefik/whoami). crun, runc and ocijail all say "executable file ... not
// found" within a moment and then end; a real shell that said "not found"
// did so after a prompt and some time.
func noShellOutput(head []byte, total int64, ran time.Duration) bool {
	if ran > 5*time.Second || total > noShellHead*2 {
		return false
	}
	out := strings.ToLower(string(head))
	return strings.Contains(out, "not found") && (strings.Contains(out, "executable") || strings.Contains(out, "/bin/sh"))
}

// execHint is why a shell failed when doctor knows: podman upgraded under its
// running API service leaves every exec "no such file or directory" while the
// CLI works, so it reads as a fjord bug. The tab says what to run instead.
func execHint(ctx context.Context, err error) string {
	if !strings.Contains(err.Error(), "no such file or directory") {
		return ""
	}
	r, ok := doctor.RunOne(ctx, doctor.Config{Engines: []string{"podman"}}, "podman-stale")
	if !ok || r.Status != doctor.Warn {
		return ""
	}
	return "\r\npodman's API service is out of date: " + r.Detail + ".\r\nFix, as root:\r\n  " +
		strings.ReplaceAll(r.Fix, "\n", "\r\n  ") + "\r\n"
}

func (s *server) requestClientAddr(r *http.Request) string {
	if r == nil {
		return ""
	}
	if s.auth != nil {
		return s.auth.clientAddr(r)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *server) recordExecHistory(name, container, service string, r *http.Request) {
	if s.hist == nil {
		return
	}
	target := service
	if target == "" {
		target = container
	}
	note := newNote(history.Exec, triggerOf(r), target)
	addr := s.requestClientAddr(r)
	if !isLocalSocket(r) && addr != "" {
		note.detail = fmt.Sprintf("%s from %s", container, addr)
	} else {
		note.detail = container
	}
	s.writeHistory(name, note, false, "")
}
