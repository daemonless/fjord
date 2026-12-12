package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/catalog"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

type spyInstallBackend struct {
	engine.Backend
	upCalled int
}

func (b *spyInstallBackend) Available() bool { return true }
func (b *spyInstallBackend) Name() string    { return "podman" }
func (b *spyInstallBackend) Up(context.Context, *stack.Stack) (io.ReadCloser, error) {
	b.upCalled++
	return io.NopCloser(strings.NewReader("up ok\n")), nil
}

func TestHandleInstallStartFalseCreatesStoppedStack(t *testing.T) {
	root := t.TempDir()
	ensureInstance(root)
	be := &spyInstallBackend{Backend: engine.Unavailable("podman")}
	srv := &server{
		manager:     stack.NewManager(filepath.Join(root, "stacks")),
		fjordRoot:   root,
		cat:         catalog.New(t.TempDir(), nil),
		hist:        history.New(root),
		backends:    map[string]engine.Backend{"podman": be},
		defEngine:   "podman",
		platformsFn: builtHere,
	}

	manifestYAML := `services:
  caddy:
    image: ghcr.io/daemonless/caddy:latest
    ports:
      - "${WEB_PORT}:80"
x-fjord:
  web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      type: port
      default: "8080"
`
	startFalse := false
	body, _ := json.Marshal(installRequest{
		Name:     "caddy-edit",
		AppID:    "caddy",
		Manifest: manifestYAML,
		Engine:   "podman",
		Values:   map[string]string{"WEB_PORT": "8180"},
		Start:    &startFalse,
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
	if be.upCalled != 0 {
		t.Fatalf("expected Up not to be called when start=false, got %d calls", be.upCalled)
	}
	if !strings.Contains(rec.Body.String(), "Stack created (stopped)") {
		t.Fatalf("expected stopped notice in output, got: %q", rec.Body.String())
	}
	st, err := srv.manager.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	if st.State == nil || st.State.DesiredState != "stopped" {
		t.Fatalf("DesiredState = %+v, want stopped", st.State)
	}
	if !strings.Contains(st.Env, "WEB_PORT=8180") {
		t.Fatalf("expected WEB_PORT=8180 in .env, got:\n%s", st.Env)
	}
	if !strings.Contains(st.Compose, "ghcr.io/daemonless/caddy") {
		t.Fatalf("expected compose saved, got:\n%s", st.Compose)
	}
}
