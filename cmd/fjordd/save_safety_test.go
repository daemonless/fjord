package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestSaveRejectsNullEmptyAndInvalidYAML(t *testing.T) {
	s := &server{
		manager:   stack.NewManager(t.TempDir()),
		backends:  map[string]engine.Backend{"podman": engine.Unavailable("podman")},
		defEngine: "podman",
	}
	orig := "services:\n  web:\n    image: nginx:latest\n"
	if err := s.manager.Save(&stack.Stack{Name: "app", Compose: orig}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"null-body", "null"},
		{"empty-body", ""},
		{"empty-compose", `{"compose":"","env":""}`},
		{"whitespace-compose", `{"compose":"   \n  ","env":""}`},
		{"invalid-yaml", `{"compose":"services: [\n","env":""}`},
		{"missing-services", `{"compose":"volumes:\n  data: {}\n","env":""}`},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/stacks/app/save", strings.NewReader(tc.body))
		s.stackSave(rec, req, "app")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d (%s), want 400", tc.name, rec.Code, rec.Body.String())
		}
		got, err := s.manager.Get("app")
		if err != nil {
			t.Fatal(err)
		}
		if got.Compose != orig {
			t.Errorf("%s: compose.yaml was modified:\n%s", tc.name, got.Compose)
		}
	}
}

func TestSettingsAndRecoveryRejectNullJSON(t *testing.T) {
	root := t.TempDir()
	mgr := stack.NewManager(root + "/stacks")
	if err := mgr.Save(&stack.Stack{Name: "app", Compose: "services:\n  web:\n    image: nginx:latest\n"}); err != nil {
		t.Fatal(err)
	}
	s := &server{
		fjordRoot: root,
		manager:   mgr,
		backends:  map[string]engine.Backend{"podman": engine.Unavailable("podman")},
		defEngine: "podman",
	}
	for _, tc := range []struct {
		name string
		call func(w http.ResponseWriter, r *http.Request)
		meth string
		path string
	}{
		{"folder-sets", s.handleFolderSets, http.MethodPut, "/api/folder-sets"},
		{"storage", s.handleStorageSettings, http.MethodPost, "/api/settings/storage"},
		{"timezone", s.handleTimezoneSettings, http.MethodPut, "/api/settings/timezone"},
		{"linux-containers", s.handleLinuxContainersSettings, http.MethodPut, "/api/settings/linux-containers"},
		{"recovery", func(w http.ResponseWriter, r *http.Request) { s.stackRecovery(w, r, "app") }, http.MethodPost, "/api/stacks/app/recovery-policy"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.meth, tc.path, strings.NewReader("null"))
		tc.call(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s with null body = %d (%s), want 400", tc.name, rec.Code, rec.Body.String())
		}
	}
}
