package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/catalog"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestResolveLogin(t *testing.T) {
	env := map[string]string{"CUSTOM_USER": "admin", "PASSWORD": "s3cret"}
	v, ok := resolveLogin(manifest.Login{User: "${CUSTOM_USER}", Password: "${PASSWORD}"}, env)
	if !ok || v.User != "admin" || v.Password != "s3cret" || v.Default {
		t.Errorf("made-up login: %+v %v", v, ok)
	}
	// The app's own default: shown, marked so the page says to change it.
	v, ok = resolveLogin(manifest.Login{User: "admin", Password: "admin123"}, env)
	if !ok || !v.Default || v.Password != "admin123" {
		t.Errorf("default login: %+v %v", v, ok)
	}
	// Installed before the app had a login: no password, so nothing to show.
	if v, ok := resolveLogin(manifest.Login{Password: "${PASSWORD}"}, map[string]string{}); ok {
		t.Errorf("no password set: %+v", v)
	}
	if v, ok := resolveLogin(manifest.Login{Note: "see Logs"}, env); !ok || v.Note != "see Logs" || v.Default {
		t.Errorf("note only: %+v %v", v, ok)
	}
}

func TestStackLoginDismissAndRestore(t *testing.T) {
	root := t.TempDir()
	catDir := filepath.Join(root, "cat")
	srcDir := filepath.Join(catDir, "default")
	if err := os.MkdirAll(filepath.Join(srcDir, "manifests"), 0o755); err != nil {
		t.Fatal(err)
	}
	compose := "x-fjord:\n  login:\n    user: admin\n    password: \"${PASSWORD}\"\nservices:\n  chromium:\n    image: example/chromium:latest\n"
	if err := os.WriteFile(filepath.Join(srcDir, "manifests", "chromium.yaml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "catalog.json"), []byte(`{"apps":[{"id":"chromium","name":"Chromium","manifest_url":"/catalog/default/manifests/chromium.yaml"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	stacksDir := filepath.Join(root, "stacks")
	stDir := filepath.Join(stacksDir, "chromium")
	if err := os.MkdirAll(stDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stDir, "compose.yaml"), []byte("services:\n  chromium:\n    image: example/chromium:latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stDir, ".env"), []byte("PASSWORD=topsecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stDir, "state.json"), []byte(`{"schema_version":1,"engine":"podman","origin":{"type":"catalog","app_id":"chromium","catalog":"default"},"pending_hints":["login"]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Upgraded stack without pending_hints must default to dismissed=true (no nag).
	upgradedDir := filepath.Join(stacksDir, "chromium-old")
	if err := os.MkdirAll(upgradedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upgradedDir, "compose.yaml"), []byte("services:\n  chromium:\n    image: example/chromium:latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upgradedDir, ".env"), []byte("PASSWORD=oldsecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upgradedDir, "state.json"), []byte(`{"schema_version":1,"engine":"podman","origin":{"type":"catalog","app_id":"chromium","catalog":"default"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &server{
		manager:   stack.NewManager(stacksDir),
		fjordRoot: root,
		cat:       catalog.New(catDir, []catalog.Source{{ID: "default", Name: "default", URL: "http://example.invalid/default"}}),
	}

	// 0. Existing upgraded stack with no pending_hints returns dismissed=true (never nags).
	rrOld := httptest.NewRecorder()
	s.stackLogin(rrOld, httptest.NewRequest(http.MethodGet, "/api/stacks/chromium-old/login", nil), "chromium-old")
	if rrOld.Code != http.StatusOK {
		t.Fatalf("GET upgraded login status=%d body=%q", rrOld.Code, rrOld.Body.String())
	}
	var gotOld stackLoginView
	if err := json.Unmarshal(rrOld.Body.Bytes(), &gotOld); err != nil {
		t.Fatal(err)
	}
	if !gotOld.Dismissed || gotOld.Password != "oldsecret" {
		t.Fatalf("upgraded stack login = %+v, want dismissed=true password=oldsecret", gotOld)
	}

	// 1. Fresh install with pending_hints=["login"] returns dismissed=false.
	rr := httptest.NewRecorder()
	s.stackLogin(rr, httptest.NewRequest(http.MethodGet, "/api/stacks/chromium/login", nil), "chromium")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET login status=%d body=%q", rr.Code, rr.Body.String())
	}
	var got stackLoginView
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.User != "admin" || got.Password != "topsecret" || got.Dismissed {
		t.Fatalf("initial login = %+v, want user=admin password=topsecret dismissed=false", got)
	}

	// 2. Invalid/null POST payloads return 400.
	for _, body := range []string{`{}`, `null`} {
		rrBad := httptest.NewRecorder()
		s.stackLoginSet(rrBad, httptest.NewRequest(http.MethodPost, "/api/stacks/chromium/login", strings.NewReader(body)), "chromium")
		if rrBad.Code != http.StatusBadRequest {
			t.Fatalf("invalid body %s status=%d, want 400", body, rrBad.Code)
		}
	}

	// 3. POST {"dismissed": true} removes HintLogin and returns dismissed=true.
	rrHide := httptest.NewRecorder()
	s.stackLoginSet(rrHide, httptest.NewRequest(http.MethodPost, "/api/stacks/chromium/login", strings.NewReader(`{"dismissed":true}`)), "chromium")
	if rrHide.Code != http.StatusOK {
		t.Fatalf("dismiss login status=%d body=%q", rrHide.Code, rrHide.Body.String())
	}
	got = stackLoginView{}
	if err := json.Unmarshal(rrHide.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Dismissed || got.Password != "topsecret" {
		t.Fatalf("after dismiss = %+v, want dismissed=true password=topsecret", got)
	}
	reloaded, err := s.manager.Get("chromium")
	if err != nil || reloaded.State == nil || reloaded.State.HasPendingHint(stack.HintLogin) {
		t.Fatalf("state.json still has HintLogin after dismiss: %+v %v", reloaded, err)
	}

	// 4. POST {"dismissed": false} re-adds HintLogin and restores banner visibility.
	rrShow := httptest.NewRecorder()
	s.stackLoginSet(rrShow, httptest.NewRequest(http.MethodPost, "/api/stacks/chromium/login", strings.NewReader(`{"dismissed":false}`)), "chromium")
	if rrShow.Code != http.StatusOK {
		t.Fatalf("restore login status=%d body=%q", rrShow.Code, rrShow.Body.String())
	}
	got = stackLoginView{}
	if err := json.Unmarshal(rrShow.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Dismissed {
		t.Fatalf("after restore = %+v, want dismissed=false", got)
	}
	reloaded, err = s.manager.Get("chromium")
	if err != nil || reloaded.State == nil || !reloaded.State.HasPendingHint(stack.HintLogin) {
		t.Fatalf("state.json missing HintLogin after restore: %+v %v", reloaded, err)
	}
}
