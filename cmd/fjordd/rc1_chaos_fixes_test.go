package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestWriteHistoryRedactsEnvSecretsInMessageAndExcerpt(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	env := "MY_API_SECRET=superSecretTok998877\nPOSTGRES_PASSWORD=p@ssw0rd!42#xyz\nSHORT_KEY=abc\n"
	if err := mgr.Save(&stack.Stack{
		Name:    "leakapp",
		Compose: "services:\n  app:\n    image: nginx:latest\n",
		Env:     env,
	}); err != nil {
		t.Fatal(err)
	}
	s := &server{
		fjordRoot: root,
		manager:   mgr,
		hist:      history.New(root),
	}
	n := newNote(history.Start, history.ByYou)
	n.excerpt = "FATAL key superSecretTok998877\nurl postgres://u:p@ssw0rd!42#xyz@db:5432/app"
	msg := "the image ghcr.io/x/repo-superSecretTok998877:p@ssw0rd!42#xyz failed"
	s.writeHistory("leakapp", n, true, msg)

	entries := s.hist.Stack("leakapp", 10)
	if len(entries) != 1 {
		t.Fatalf("expected 1 history entry, got %d", len(entries))
	}
	for _, secret := range []string{"superSecretTok998877", "p@ssw0rd!42#xyz"} {
		if strings.Contains(entries[0].Message, secret) {
			t.Errorf("secret %q leaked in History Message: %q", secret, entries[0].Message)
		}
		if strings.Contains(entries[0].Excerpt, secret) {
			t.Errorf("secret %q leaked in History Excerpt: %q", secret, entries[0].Excerpt)
		}
	}
	if !strings.Contains(entries[0].Message, "[redacted]") {
		t.Errorf("expected [redacted] marker in Message: %q", entries[0].Message)
	}
}

func TestNetworkDeleteRejectsInvalidNamesWith400(t *testing.T) {
	s := &server{
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": &fakeNetBackend{}},
	}
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodDelete, "/api/networks/../../tmp"},
		{http.MethodPut, "/api/networks/lan;id"},
		{http.MethodPost, "/api/networks/../bad/remake"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"mtu":1400}`))
		rec := httptest.NewRecorder()
		s.handleNetworkDelete(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s = %d (%s), want 400", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

type idleDeleteBackend struct {
	engine.Backend
}

func (idleDeleteBackend) Down(context.Context, *stack.Stack) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func (idleDeleteBackend) Status(context.Context, *stack.Stack) (engine.StackStatus, error) {
	return engine.StackStatus{State: "stopped"}, nil
}

func (idleDeleteBackend) Networks(context.Context) ([]engine.Network, error) { return nil, nil }

func TestDeleteCorruptStackStateWithNoContainers(t *testing.T) {
	root := t.TempDir()
	stacksDir := filepath.Join(root, "stacks")
	mgr := stack.NewManager(stacksDir)

	// Corrupt stack on disk: invalid compose.yaml and corrupt state.json -> EngineName() == "".
	dir := filepath.Join(stacksDir, "corrupt")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: [unclosed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{bad json"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &server{
		fjordRoot: root,
		manager:   mgr,
		hist:      history.New(root),
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": idleDeleteBackend{engine.Unavailable("podman")}},
	}
	code, msg := s.removeStack("corrupt", false, history.ByYou)
	if code != 0 {
		t.Fatalf("expected corrupt stack delete to succeed, got %d: %s", code, msg)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("corrupt stack directory still exists after delete")
	}

	// Contrast: a stack bound to a genuinely missing engine ("appjail") MUST still refuse with 409.
	if err := mgr.Save(&stack.Stack{
		Name:    "jailapp",
		Compose: "services:\n  app:\n    image: nginx:latest\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("jailapp", &stack.State{Engine: "appjail"}); err != nil {
		t.Fatal(err)
	}
	code, msg = s.removeStack("jailapp", false, history.ByYou)
	if code != http.StatusConflict {
		t.Fatalf("expected 409 when bound engine appjail is unavailable, got %d: %s", code, msg)
	}
}
