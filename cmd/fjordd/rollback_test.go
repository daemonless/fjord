package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

type setTagTestBackend struct {
	engine.Backend
	running []engine.RunningImage
}

func (b setTagTestBackend) Capabilities() engine.Capabilities {
	return engine.Capabilities{PinServices: true, UpdateServices: true}
}

func (b setTagTestBackend) RunningImages(context.Context, *stack.Stack) ([]engine.RunningImage, error) {
	return b.running, nil
}

func (b setTagTestBackend) Update(context.Context, *stack.Stack, []string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("updated\n")), nil
}

func TestStackSetTagRecordsPreviousComposeBeforeOverwrite(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	s := &server{
		manager:   mgr,
		fjordRoot: root,
		hist:      history.New(root),
		backends: map[string]engine.Backend{
			"podman": setTagTestBackend{
				Backend: engine.Unavailable("podman"),
				running: []engine.RunningImage{
					{Service: "gitea", Ref: "ghcr.io/example/gitea:1.22", Digest: "sha256:old122"},
				},
			},
		},
	}

	origCompose := "services:\n  gitea:\n    image: ghcr.io/example/gitea:1.22\n"
	if err := mgr.Save(&stack.Stack{Name: "gitea", Compose: origCompose}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("gitea", &stack.State{SchemaVersion: 1, Engine: "podman", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}

	// Change version to 28.4.0 with update=false first, then runDetachedUpdate:
	// Rollback["gitea"].Compose must keep :1.22 rather than :28.4.0.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/stacks/gitea/set-tag",
		strings.NewReader(`{"service":"gitea","tag":"28.4.0","update":false}`))
	s.handleStackRoutes(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("set-tag status=%d body=%s", rec.Code, rec.Body.String())
	}

	state, err := mgr.LoadState("gitea")
	if err != nil {
		t.Fatal(err)
	}
	if got := state.Rollback["gitea"].Compose; got != "ghcr.io/example/gitea:1.22" {
		t.Fatalf("after set-tag: Rollback.Compose = %q, want ghcr.io/example/gitea:1.22", got)
	}

	// Now run updateStream / runDetachedUpdate while container still reports old122:
	// recordRollback must NOT clobber Rollback.Compose with :28.4.0.
	_ = s.runDetachedUpdate("gitea", []string{"gitea"}, history.ByYou)
	state, _ = mgr.LoadState("gitea")
	if got := state.Rollback["gitea"].Compose; got != "ghcr.io/example/gitea:1.22" {
		t.Fatalf("after detached update: Rollback.Compose = %q, want ghcr.io/example/gitea:1.22", got)
	}
}

func TestStackUnpinPreservesTagWhenRollbackRefIsDigestOnly(t *testing.T) {
	s := unpinFixture(t, "services:\n  gitea:\n    image: ghcr.io/example/gitea:pkg\n")
	s.backends = map[string]engine.Backend{
		"podman": setTagTestBackend{Backend: engine.Unavailable("podman")},
	}
	s.manager.SetEngine("app", "podman")

	// Podman recorded a tagless ImageName (repo@sha256:...) while Compose had :pkg.
	_ = s.manager.UpdateState("app", func(st *stack.State) *stack.State {
		st.Engine = "podman"
		st.Rollback = map[string]stack.RollbackImage{
			"gitea": {
				Compose: "ghcr.io/example/gitea:pkg",
				Ref:     "ghcr.io/example/gitea@sha256:oldpkg",
				Digest:  "sha256:oldpkg",
			},
		}
		return st
	})

	// 1. stackRollback preserves :pkg in the pinned image ref.
	rbRec := httptest.NewRecorder()
	rbReq := httptest.NewRequest(http.MethodPost, "/api/stacks/app/rollback", strings.NewReader(`{"services":["gitea"]}`))
	s.handleStackRoutes(rbRec, rbReq)
	if rbRec.Code != http.StatusOK {
		t.Fatalf("rollback status=%d body=%s", rbRec.Code, rbRec.Body.String())
	}
	afterRB, _ := s.manager.Get("app")
	if !strings.Contains(afterRB.Compose, "ghcr.io/example/gitea:pkg@sha256:oldpkg") {
		t.Fatalf("expected rollback to keep :pkg tag, got:\n%s", afterRB.Compose)
	}

	// 2. Even if compose already holds a tagless digest pin (repo@sha256:...),
	// stackUnpin recovers :pkg from Rollback.Compose instead of writing bare repo.
	_, _ = s.manager.Update("app", func(cur *stack.Stack) error {
		cur.Compose = "services:\n  gitea:\n    image: ghcr.io/example/gitea@sha256:oldpkg\n"
		return nil
	})
	unpinRec := postUnpin(s, "app", `{"service":"gitea"}`)
	if unpinRec.Code != http.StatusNoContent {
		t.Fatalf("unpin status=%d body=%s", unpinRec.Code, unpinRec.Body.String())
	}
	afterUnpin, _ := s.manager.Get("app")
	if !strings.Contains(afterUnpin.Compose, "image: ghcr.io/example/gitea:pkg") {
		t.Fatalf("expected unpin to restore :pkg tag, got:\n%s", afterUnpin.Compose)
	}

	// 3. With no rollback entry at all, unpinning a tagless digest ref falls back
	// to :latest rather than leaving a tagless image: repo.
	_, _ = s.manager.Update("app", func(cur *stack.Stack) error {
		cur.Compose = "services:\n  gitea:\n    image: ghcr.io/example/gitea@sha256:oldpkg\n"
		return nil
	})
	_ = s.manager.UpdateState("app", func(st *stack.State) *stack.State {
		st.Rollback = nil
		return st
	})
	unpinRec2 := postUnpin(s, "app", `{"service":"gitea"}`)
	if unpinRec2.Code != http.StatusNoContent {
		t.Fatalf("unpin without rollback status=%d body=%s", unpinRec2.Code, unpinRec2.Body.String())
	}
	afterFallback, _ := s.manager.Get("app")
	if !strings.Contains(afterFallback.Compose, "image: ghcr.io/example/gitea:latest") {
		t.Fatalf("expected unpin fallback to :latest instead of bare repo, got:\n%s", afterFallback.Compose)
	}
}

func TestStackSetTagFailurePreservesRollback(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	s := &server{
		manager:   mgr,
		fjordRoot: root,
		hist:      history.New(root),
		backends: map[string]engine.Backend{
			"podman": setTagTestBackend{
				Backend: engine.Unavailable("podman"),
				running: []engine.RunningImage{
					{Service: "gitea-redis", Ref: "ghcr.io/example/redis:7.2", Digest: "sha256:curr72"},
				},
			},
		},
	}
	if err := mgr.Save(&stack.Stack{
		Name:     "gitea",
		Compose:  "services:\n  gitea:\n    image: ghcr.io/example/gitea:1.22\n",
		Director: "services:\n  other: {}\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("gitea", &stack.State{
		SchemaVersion: 1,
		Engine:        "podman",
		DesiredState:  "running",
		Rollback: map[string]stack.RollbackImage{
			"gitea-redis": {
				Compose: "ghcr.io/example/redis:7.0",
				Ref:     "ghcr.io/example/redis:7.0",
				Digest:  "sha256:prev70",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Failing directorSetTag write must not overwrite existing Rollback entry.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/stacks/gitea/set-tag",
		strings.NewReader(`{"service":"gitea-redis","tag":"7.4","update":false}`))
	s.handleStackRoutes(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("expected non-200 for missing director service, got %d", rec.Code)
	}
	state, _ := mgr.LoadState("gitea")
	if got := state.Rollback["gitea-redis"].Digest; got != "sha256:prev70" {
		t.Fatalf("Rollback digest clobbered on failed set-tag: got %q, want sha256:prev70", got)
	}
}
