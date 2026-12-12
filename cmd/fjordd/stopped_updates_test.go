package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/daemonless/fjord/pkg/stack"
	"github.com/daemonless/fjord/pkg/updates"
)

func TestFleetUpdatesSkipsStoppedUnlessEnabled(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))

	for _, tc := range []struct {
		name    string
		desired string
	}{
		{"running-app", "running"},
		{"stopped-app", "stopped"},
	} {
		if err := mgr.Save(&stack.Stack{
			Name:    tc.name,
			Compose: "services:\n  app:\n    image: nginx:latest\n",
		}); err != nil {
			t.Fatal(err)
		}
		if err := mgr.SaveState(tc.name, &stack.State{
			Engine:       "podman",
			DesiredState: tc.desired,
		}); err != nil {
			t.Fatal(err)
		}
	}

	fleet := &fleetUpdates{
		results: map[string]updates.Status{
			"running-app": {State: "available", Services: []updates.ServiceStatus{{Service: "app", State: "available"}}},
			"stopped-app": {State: "available", Services: []updates.ServiceStatus{{Service: "app", State: "available"}}},
		},
	}

	gotDefault := fleet.current(mgr, false)
	if _, ok := gotDefault["running-app"]; !ok {
		t.Fatal("expected running-app in default fleet updates")
	}
	if _, ok := gotDefault["stopped-app"]; ok {
		t.Fatal("expected stopped-app omitted when checkStopped=false")
	}

	gotEnabled := fleet.current(mgr, true)
	if _, ok := gotEnabled["running-app"]; !ok {
		t.Fatal("expected running-app when checkStopped=true")
	}
	if _, ok := gotEnabled["stopped-app"]; !ok {
		t.Fatal("expected stopped-app included when checkStopped=true")
	}
}

func TestAutoUpdateCheckStoppedSettingRoundTrip(t *testing.T) {
	root := t.TempDir()
	srv := &server{
		fjordRoot: root,
		manager:   stack.NewManager(filepath.Join(root, "stacks")),
		auto:      newAutoState(root),
	}
	// Mark refreshing in-flight so POST checkStopped:true records rerun instead
	// of spawning a background refreshFleet goroutine that outlives the test.
	srv.fleet.refreshing = true

	// Default is false.
	rec := httptest.NewRecorder()
	srv.handleAutoUpdate(rec, httptest.NewRequest(http.MethodGet, "/api/autoupdate", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/autoupdate HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["checkStopped"] != false {
		t.Fatalf("default checkStopped = %v, want false", body["checkStopped"])
	}

	// Toggle on.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/autoupdate", bytes.NewBufferString(`{"checkStopped":true}`))
	srv.handleAutoUpdate(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /api/autoupdate HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if !srv.fleet.rerun {
		t.Fatal("expected fleet.rerun=true when checkStopped enabled during in-flight refresh")
	}

	// Verify persisted.
	if !loadSettings(root).CheckStoppedUpdates {
		t.Fatal("expected CheckStoppedUpdates persisted as true")
	}
	rec = httptest.NewRecorder()
	srv.handleAutoUpdate(rec, httptest.NewRequest(http.MethodGet, "/api/autoupdate", nil))
	body = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["checkStopped"] != true {
		t.Fatalf("checkStopped after POST = %v, want true", body["checkStopped"])
	}
}

func TestHandleUpdateAllSkipsStoppedStacks(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(filepath.Join(root, "stacks"))
	if err := mgr.Save(&stack.Stack{
		Name:    "stopped-app",
		Compose: "services:\n  app:\n    image: nginx:latest\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SaveState("stopped-app", &stack.State{
		Engine:       "podman",
		DesiredState: "stopped",
	}); err != nil {
		t.Fatal(err)
	}

	srv := &server{
		fjordRoot: root,
		manager:   mgr,
		fleet: fleetUpdates{
			results: map[string]updates.Status{
				"stopped-app": {State: "available", Services: []updates.ServiceStatus{{Service: "app", State: "available"}}},
			},
		},
	}

	// Empty body: stopped stack is not targeted.
	rec := httptest.NewRecorder()
	srv.handleUpdateAll(rec, httptest.NewRequest(http.MethodPost, "/api/updates", bytes.NewBufferString(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/updates {} HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var res struct {
		Updating []string `json:"updating"`
		Skipped  []string `json:"skipped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Updating) != 0 {
		t.Fatalf("expected no stacks updating, got %v", res.Updating)
	}

	// Explicit stacks body: stopped stack is skipped when checkStopped is false.
	rec = httptest.NewRecorder()
	srv.handleUpdateAll(rec, httptest.NewRequest(http.MethodPost, "/api/updates", bytes.NewBufferString(`{"stacks":["stopped-app"]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/updates explicit HTTP %d: %s", rec.Code, rec.Body.String())
	}
	res = struct {
		Updating []string `json:"updating"`
		Skipped  []string `json:"skipped"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Updating) != 0 || len(res.Skipped) != 1 || res.Skipped[0] != "stopped-app" {
		t.Fatalf("explicit stopped stack: updating=%v skipped=%v, want updating=[] skipped=[stopped-app]", res.Updating, res.Skipped)
	}
}
