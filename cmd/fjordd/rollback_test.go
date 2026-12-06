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
	"github.com/daemonless/fjord/pkg/updates"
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

func TestHoldKeyForImageRollingAndVersionTags(t *testing.T) {
	cases := []struct {
		service string
		img     string
		want    string
	}{
		{"radarr", "ghcr.io/daemonless/radarr:pkg@sha256:badpkg", "sha256:badpkg"},
		{"radarr", "ghcr.io/daemonless/radarr:pkg-latest@sha256:badpkglatest", "sha256:badpkglatest"},
		{"radarr", "ghcr.io/daemonless/radarr:nightly@sha256:badnightly", "sha256:badnightly"},
		{"radarr", "ghcr.io/daemonless/radarr:latest@sha256:badlatest", "sha256:badlatest"},
		{"radarr", `{"radarr":"ghcr.io/daemonless/radarr:pkg@sha256:fromjson"}`, "sha256:fromjson"},
		{"radarr", "ghcr.io/daemonless/radarr:5.14.0@sha256:ver514", "ghcr.io/daemonless/radarr:5.14.0"},
		{"radarr", "ghcr.io/daemonless/radarr:v5.14.0@sha256:verv514", "ghcr.io/daemonless/radarr:v5.14.0"},
		{"db", "postgres:16@sha256:pg16", "postgres:16"},
	}
	for _, tc := range cases {
		if got := holdKeyForImage(tc.service, tc.img); got != tc.want {
			t.Errorf("holdKeyForImage(%q, %q) = %q, want %q", tc.service, tc.img, got, tc.want)
		}
	}
	// Podman-qualified docker.io/library/... hold matches bare compose image upgrade.
	if !isCandidateHeld(context.Background(), "docker.io/library/postgres:16", updates.ServiceStatus{
		Service: "db", Image: "postgres:15", State: "upgrade", NewTag: "16",
	}) {
		t.Fatal("expected docker.io/library/postgres:16 hold to match bare postgres:15 -> 16 upgrade")
	}
}

func TestAutoHoldEnforcementAndUnpinClear(t *testing.T) {
	s := unpinFixture(t, "services:\n  gitea:\n    image: ghcr.io/example/gitea:pkg\n")
	s.backends = map[string]engine.Backend{
		"podman": setTagTestBackend{Backend: engine.Unavailable("podman")},
	}
	s.manager.SetEngine("app", "podman")

	// 1. Neither pinned nor held -> 400.
	if rec := postUnpin(s, "app", `{"service":"gitea"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unpin when neither pinned nor held: got %d, want 400", rec.Code)
	}

	// 2. Setting a hold on an unpinned moving-tag service records bare digest.
	rec := postUnpin(s, "app", `{"service":"gitea","hold":"{\"gitea\":\"ghcr.io/example/gitea:pkg@sha256:badpkg\"}"}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("set hold via unpin: status=%d body=%s", rec.Code, rec.Body.String())
	}
	state, _ := s.manager.LoadState("app")
	if got := state.AutoHold["gitea"]; got != "sha256:badpkg" {
		t.Fatalf("AutoHold[gitea] = %q, want sha256:badpkg", got)
	}

	// 3. applyAutoHold suppresses the skipped digest ("held") while letting newer digests through ("available").
	ctx := context.Background()
	skipped := updates.Status{
		State:  "available",
		Tag:    "pkg",
		Latest: "sha256:badpkg",
		Services: []updates.ServiceStatus{{
			Service: "gitea",
			Image:   "ghcr.io/example/gitea:pkg",
			State:   "available",
			Tag:     "pkg",
			Latest:  "sha256:badpkg",
		}},
	}
	if got := s.applyAutoHold(ctx, state, skipped); got.State != "held" || got.Services[0].State != "held" {
		t.Fatalf("expected skipped digest marked held, got %+v", got)
	}

	newer := skipped
	newer.Latest = "sha256:goodpkg"
	newer.Services = []updates.ServiceStatus{{
		Service: "gitea",
		Image:   "ghcr.io/example/gitea:pkg",
		State:   "available",
		Tag:     "pkg",
		Latest:  "sha256:goodpkg",
	}}
	if got := s.applyAutoHold(ctx, state, newer); got.State != "available" || got.Services[0].State != "available" {
		t.Fatalf("expected newer digest to remain available, got %+v", got)
	}

	// 4. Un-skipping an unpinned service via POST /unpin clears AutoHold cleanly (204).
	if rec := postUnpin(s, "app", `{"service":"gitea"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("clear hold via unpin: status=%d body=%s", rec.Code, rec.Body.String())
	}
	state, _ = s.manager.LoadState("app")
	if len(state.AutoHold) != 0 {
		t.Fatalf("expected AutoHold cleared after unpin, got %+v", state.AutoHold)
	}

	// 5. Rollback outcome preserves AutoHold; successful update outcome and set-tag clear it.
	_ = s.manager.UpdateState("app", func(st *stack.State) *stack.State {
		st.AutoHold = map[string]string{"gitea": "ghcr.io/example/gitea:1.23"}
		return st
	})
	s.settleOutcome("app", "update", newNote(history.Rollback, history.ByYou, "gitea"), false, "")
	state, _ = s.manager.LoadState("app")
	if state.AutoHold["gitea"] == "" {
		t.Fatal("rollback outcome must not clear AutoHold")
	}

	s.settleOutcome("app", "update", newNote(history.Update, history.ByYou, "gitea"), false, "")
	state, _ = s.manager.LoadState("app")
	if len(state.AutoHold) != 0 {
		t.Fatalf("successful update must clear AutoHold, got %+v", state.AutoHold)
	}

	_ = s.manager.UpdateState("app", func(st *stack.State) *stack.State {
		st.AutoHold = map[string]string{"gitea": "ghcr.io/example/gitea:1.23"}
		return st
	})
	setTagRec := httptest.NewRecorder()
	setTagReq := httptest.NewRequest(http.MethodPost, "/api/stacks/app/set-tag",
		strings.NewReader(`{"service":"gitea","tag":"1.24","update":false}`))
	s.handleStackRoutes(setTagRec, setTagReq)
	if setTagRec.Code != http.StatusOK {
		t.Fatalf("set-tag status=%d body=%s", setTagRec.Code, setTagRec.Body.String())
	}
	state, _ = s.manager.LoadState("app")
	if len(state.AutoHold) != 0 {
		t.Fatalf("set-tag must clear AutoHold, got %+v", state.AutoHold)
	}
}
