package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

// A running host-network service owns its ports whatever its container is
// called: container_name: pkg-cache is not pkg-cache_pkg-cache_1.
func TestOwnsHostPortBySeviceWhenTheNameDiffers(t *testing.T) {
	hp := hostPort{key: "80/tcp", port: 80, proto: "tcp", service: "pkg-cache", container: "pkg-cache_pkg-cache_1"}
	if !ownsHostPort(hp, map[string]bool{"pkg-cache": true}, map[string]bool{"pkg-cache": true}) {
		t.Fatal("a running service with its own container name should own its port")
	}
	if !ownsHostPort(hp, map[string]bool{"pkg-cache_pkg-cache_1": true}, nil) {
		t.Fatal("the engine's default name should still match")
	}
	if ownsHostPort(hp, map[string]bool{"pkg-cache": false}, map[string]bool{"pkg-cache": false}) {
		t.Fatal("a stopped service holds nothing")
	}
}

func TestPreflightAndDetailReportCorruptCompose(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(root)
	st := &stack.Stack{
		Name:    "broken",
		Compose: "services: [:::broken",
	}
	if err := mgr.Save(st); err != nil {
		t.Fatal(err)
	}
	s := &server{
		manager:  mgr,
		backends: map[string]engine.Backend{"podman": engine.Unavailable("podman")},
		live:     newLiveStatus(),
	}

	problems := s.preflight(context.Background(), st)
	if len(problems) == 0 || !strings.Contains(problems[0], "invalid compose YAML") {
		t.Fatalf("preflight(corrupt compose) = %v, want invalid compose YAML error", problems)
	}

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stacks/broken", nil)
	s.stackDetail(rr, req, "broken")
	if rr.Code != http.StatusOK {
		t.Fatalf("stackDetail status = %d, want 200", rr.Code)
	}
	var got struct {
		ComposeError string `json:"composeError"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode stackDetail: %v", err)
	}
	if !strings.Contains(got.ComposeError, "invalid compose YAML") {
		t.Fatalf("stackDetail composeError = %q, want invalid compose YAML", got.ComposeError)
	}
}
