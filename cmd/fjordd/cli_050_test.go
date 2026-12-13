package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestIsCLIInvocation050(t *testing.T) {
	for _, cmd := range []string{"history", "checks", "snapshot", "validate"} {
		if !isCLIInvocation([]string{"fjordd", cmd}) {
			t.Errorf("isCLIInvocation([fjordd %s]) = false, want true", cmd)
		}
	}
}

func TestCLIHelpExitZero(t *testing.T) {
	// Point socket at a nonexistent path so any attempt to look up "--help"
	// as a stack name fails immediately instead of returning 0.
	t.Setenv("FJORD_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
	t.Setenv("FJORD_URL", "")

	positional := [][]string{
		{"up", "--help"},
		{"up", "-h"},
		{"down", "--help"},
		{"restart", "--help"},
		{"rollback", "--help"},
		{"exec", "--help"},
		{"catalog", "--help"},
		{"ls", "--help"},
		{"status", "--help"},
		{"update", "--help"},
		{"logs", "--help"},
		{"delete", "--help"},
		{"install", "--help"},
		{"prune", "--help"},
		{"history", "--help"},
		{"checks", "--help"},
		{"snapshot", "--help"},
		{"validate", "--help"},
	}
	for _, args := range positional {
		var out, errBuf bytes.Buffer
		code := runCLI(append([]string{"fjord"}, args...), strings.NewReader(""), &out, &errBuf)
		if code != 0 {
			t.Errorf("fjord %s exited %d, want 0 (stdout=%q stderr=%q)", strings.Join(args, " "), code, out.String(), errBuf.String())
		}
		combined := strings.ToLower(out.String() + errBuf.String())
		if !strings.Contains(combined, "usage") {
			t.Errorf("fjord %s did not print usage: stdout=%q stderr=%q", strings.Join(args, " "), out.String(), errBuf.String())
		}
	}
}

func TestCLIHistory(t *testing.T) {
	sockPath, srv, _ := setupCLITestServer(t)
	srv.hist = history.New(srv.fjordRoot)

	t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	if err := srv.manager.Save(&stack.Stack{
		Name:        "radarr",
		DisplayName: "Radarr",
		Compose:     "services:\n  radarr:\n    image: ghcr.io/example/radarr:latest\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.hist.Append(history.Entry{
		At:      t1,
		Stack:   "sonarr",
		Action:  history.Update,
		Trigger: history.ByAutomatic,
		Result:  history.OK,
		Changes: []history.Change{{
			Service: "sonarr",
			From:    &history.Image{Ref: "ghcr.io/example/sonarr:4.0"},
			To:      &history.Image{Ref: "ghcr.io/example/sonarr:4.1"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.hist.Append(history.Entry{
		At:      t2,
		Stack:   "radarr",
		Action:  history.Update,
		Trigger: history.ByCLI,
		Result:  history.Failed,
		Message: "container radarr exited with code 1",
		Excerpt: "pulling image...\n[error] container radarr exited with code 1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.hist.Append(history.Entry{
		At:      t3,
		Stack:   "radarr",
		Action:  history.Start,
		Trigger: history.ByYou,
		Result:  history.OK,
	}); err != nil {
		t.Fatal(err)
	}

	// Fleet history with --limit
	code, out, errStr := runCLIWithSocket(t, sockPath, "", "history", "--limit", "2")
	if code != 0 {
		t.Fatalf("history failed (code=%d): %s", code, errStr)
	}
	for _, want := range []string{"TIME", "STACK", "ACTION", "TRIGGER", "OUTCOME", "SUMMARY", "radarr", "start", "container radarr exited with code 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("fleet history missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "sonarr") {
		t.Errorf("fleet history --limit 2 should omit oldest entry sonarr:\n%s", out)
	}

	// Stack history includes latest failure excerpt even when followed by an ok entry
	code, out, errStr = runCLIWithSocket(t, sockPath, "", "history", "Radarr")
	if code != 0 {
		t.Fatalf("stack history failed (code=%d): %s", code, errStr)
	}
	if !strings.Contains(out, "Latest failure excerpt") || !strings.Contains(out, "pulling image...") {
		t.Errorf("stack history missing failed log excerpt:\n%s", out)
	}

	// Deleted stack history still works via fallback
	code, out, errStr = runCLIWithSocket(t, sockPath, "", "history", "sonarr", "--json")
	if code != 0 {
		t.Fatalf("history sonarr --json failed (code=%d): %s", code, errStr)
	}
	var got []history.Entry
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 1 || got[0].Stack != "sonarr" {
		t.Fatalf("history sonarr --json = %q (err=%v)", out, err)
	}
}

func TestCLIChecks(t *testing.T) {
	var fixedID string
	var fixStream string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/setup":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(struct {
				doctor.Report
				Muted []string `json:"muted"`
			}{
				Report: doctor.Report{
					OS:         "freebsd",
					Mode:       "host",
					CanInstall: true,
					Checks: []doctor.Result{
						{ID: "podman", Name: "Podman socket", Status: doctor.OK, Detail: "answering"},
						{ID: "epair", Name: "cni-epair plugin", Status: doctor.Fail, Detail: "missing", Installable: true},
						{ID: "pf", Name: "PF anchors", Status: doctor.Warn, Detail: "not loaded", Fix: "service pf reload"},
					},
				},
				Muted: []string{},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/setup/install":
			var req struct {
				ID string `json:"id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			fixedID = req.ID
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, fixStream)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	t.Setenv("FJORD_URL", ts.URL)

	run := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := runCLI(append([]string{"fjord"}, args...), strings.NewReader(""), &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	// Table view
	code, out, errStr := run("checks")
	if code != 0 {
		t.Fatalf("checks failed (code=%d): %s", code, errStr)
	}
	for _, want := range []string{"STATUS", "ID", "CHECK", "DETAIL", "fjord checks --fix epair", "service pf reload"} {
		if !strings.Contains(out, want) {
			t.Errorf("checks output missing %q:\n%s", want, out)
		}
	}

	// JSON view
	code, out, errStr = run("checks", "--json")
	if code != 0 {
		t.Fatalf("checks --json failed (code=%d): %s", code, errStr)
	}
	var parsed doctor.Report
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || len(parsed.Checks) != 3 {
		t.Fatalf("checks --json invalid: err=%v out=%q", err, out)
	}

	// --fix success
	fixStream = "installing cni-epair...\n[done]\n"
	code, out, errStr = run("checks", "--fix", "epair")
	if code != 0 || fixedID != "epair" || !strings.Contains(out, "[done]") {
		t.Fatalf("checks --fix success failed: code=%d fixedID=%q out=%q err=%q", code, fixedID, out, errStr)
	}

	// --fix failure exits non-zero on [error]
	fixStream = "installing...\n[error] pkg failed\n"
	code, out, errStr = run("checks", "--fix", "epair")
	if code == 0 || !strings.Contains(errStr, "pkg failed") {
		t.Fatalf("checks --fix [error] should exit non-zero: code=%d out=%q err=%q", code, out, errStr)
	}
}

func TestCLISnapshotNonZFS(t *testing.T) {
	sockPath, srv, _ := setupCLITestServer(t)
	if err := srv.manager.Save(&stack.Stack{
		Name:    "radarr",
		Compose: "services:\n  radarr:\n    image: ghcr.io/example/radarr:latest\n",
	}); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"snapshot", "radarr"},
		{"snapshot", "radarr", "save", "--note", "before"},
		{"snapshot", "radarr", "restore", "snap1", "--yes"},
	} {
		code, _, errStr := runCLIWithSocket(t, sockPath, "", args...)
		if code == 0 {
			t.Fatalf("fjord %s should fail without ZFS dataset", strings.Join(args, " "))
		}
		if !strings.Contains(errStr, "ZFS") {
			t.Errorf("fjord %s error = %q, want clear ZFS dataset message", strings.Join(args, " "), errStr)
		}
	}
}

func TestCLISnapshotLifecycle(t *testing.T) {
	var (
		hasDataset    = true
		saveNote      string
		keptSnap      string
		keptForever   bool
		restoreBodies []map[string]any
		restoreStream string
		postState     = "running"
		histOutcome   = history.OK
		histMessage   string
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/stacks/radarr":
			_ = json.NewEncoder(w).Encode(stackWithStatus{
				Stack: &stack.Stack{
					Name:  "radarr",
					State: &stack.State{DesiredState: "running"},
				},
				Status: engine.StackStatus{State: postState},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/stacks/radarr/restore-points":
			resp := restorePointsResponse{
				HasZFS: hasDataset,
			}
			if hasDataset {
				resp.Dataset = "zroot/containers/radarr"
				resp.Snapshots = []restorePointView{{
					Name:        "zroot/containers/radarr@fjord-manual-100",
					Kind:        "manual",
					Note:        "pre-upgrade",
					CreatedAt:   time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC),
					KeepForever: true,
				}}
				resp.KeptCopies = []dataset.KeptCopy{{
					Dataset:   "zroot/containers/radarr.kept-2026-05-01-090000",
					Kind:      "restore",
					CreatedAt: time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC),
					Version:   "6.0",
				}}
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodPost && r.URL.Path == "/api/stacks/radarr/snapshots":
			var req struct {
				Note string `json:"note"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			saveNote = req.Note
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"snapshot": "zroot/containers/radarr@fjord-manual-200",
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/stacks/radarr/snapshots":
			var req struct {
				Snapshot string `json:"snapshot"`
				Forever  bool   `json:"forever"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			keptSnap = req.Snapshot
			keptForever = req.Forever
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/stacks/radarr/restore":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			restoreBodies = append(restoreBodies, req)
			if req["mode"] == "app" {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(w, restoreStream)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":          true,
				"keptDataset": "zroot/containers/radarr.kept-2026-05-01-120000",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/stacks/radarr/history":
			_ = json.NewEncoder(w).Encode([]history.Entry{{
				At:      time.Now().UTC(),
				Stack:   "radarr",
				Action:  history.Rollback,
				Trigger: history.ByCLI,
				Result:  histOutcome,
				Message: histMessage,
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	t.Setenv("FJORD_URL", ts.URL)

	run := func(stdin string, tty bool, args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		c := newCLIClient(strings.NewReader(stdin), &out, &errBuf)
		c.isTTY = func() bool { return tty }
		if err := c.run(t.Context(), args); err != nil {
			if err == errSilent {
				return 1, out.String(), errBuf.String()
			}
			errBuf.WriteString("fjord: " + err.Error() + "\n")
			return 1, out.String(), errBuf.String()
		}
		return 0, out.String(), errBuf.String()
	}

	// list (default)
	code, out, errStr := run("", false, "snapshot", "radarr")
	if code != 0 {
		t.Fatalf("snapshot list failed: %s", errStr)
	}
	for _, want := range []string{"SNAPSHOT", "KIND", "CREATED", "KEEP", "NOTE", "fjord-manual-100", "pre-upgrade", "Kept copies:", "arr.kept-"} {
		if !strings.Contains(out, want) {
			t.Errorf("snapshot list missing %q:\n%s", want, out)
		}
	}

	// list --json
	code, out, errStr = run("", false, "snapshot", "radarr", "list", "--json")
	if code != 0 {
		t.Fatalf("snapshot list --json failed: %s", errStr)
	}
	var rp restorePointsResponse
	if err := json.Unmarshal([]byte(out), &rp); err != nil || len(rp.Snapshots) != 1 {
		t.Fatalf("snapshot list --json invalid: err=%v out=%q", err, out)
	}

	// save --note --keep-forever
	code, out, errStr = run("", false, "snapshot", "radarr", "save", "--note", "before edit", "--keep-forever")
	if code != 0 {
		t.Fatalf("snapshot save failed: %s", errStr)
	}
	if saveNote != "before edit" || keptSnap != "zroot/containers/radarr@fjord-manual-200" || !keptForever {
		t.Fatalf("save params mismatch: note=%q kept=%q forever=%v", saveNote, keptSnap, keptForever)
	}
	if !strings.Contains(out, "kept forever") {
		t.Errorf("save output = %q", out)
	}

	// restore without --yes on non-TTY fails fast
	code, _, errStr = run("", false, "snapshot", "radarr", "restore", "fjord-manual-100")
	if code == 0 || !strings.Contains(errStr, "--yes") {
		t.Fatalf("non-TTY restore without --yes should fail with --yes hint: code=%d err=%q", code, errStr)
	}

	// restore on TTY with 'n' aborts
	code, out, errStr = run("n\n", true, "snapshot", "radarr", "restore", "fjord-manual-100")
	if code == 0 || !strings.Contains(out, "[y/N]:") || !strings.Contains(errStr, "aborted") {
		t.Fatalf("TTY restore 'n' should abort: code=%d out=%q err=%q", code, out, errStr)
	}

	// restore on TTY with 'y' expands short snapshot name and reports running state
	code, out, errStr = run("y\n", true, "snapshot", "radarr", "restore", "fjord-manual-100")
	if code != 0 {
		t.Fatalf("TTY restore 'y' failed: %s", errStr)
	}
	if got := restoreBodies[len(restoreBodies)-1]; got["snapshot"] != "zroot/containers/radarr@fjord-manual-100" || got["mode"] != "both" {
		t.Fatalf("restore payload = %+v", got)
	}
	if !strings.Contains(out, "Stack state: running") {
		t.Errorf("restore output missing verified state: %q", out)
	}

	// restore --yes when post-restore restart fails exits non-zero while reporting kept copy
	postState = "stopped"
	histOutcome = history.Failed
	histMessage = "Data restored from 2026-05-01 10:00, but the app did not start: container exited"
	code, out, errStr = run("", false, "snapshot", "radarr", "restore", "zroot/containers/radarr@fjord-manual-100", "--yes")
	if code == 0 || !strings.Contains(out, "kept previous data") || !strings.Contains(errStr, "did not start") {
		t.Fatalf("failed post-restore restart should exit non-zero: code=%d out=%q err=%q", code, out, errStr)
	}

	// restore --app-only --yes streams app rollback
	restoreStream = "rolling back radarr...\n[fjord] radarr has stayed up\n"
	code, out, errStr = run("", false, "snapshot", "radarr", "restore", "fjord-update-99", "--app-only", "--yes")
	if code != 0 {
		t.Fatalf("restore --app-only failed: %s", errStr)
	}
	if got := restoreBodies[len(restoreBodies)-1]; got["mode"] != "app" || got["snapshot"] != "zroot/containers/radarr@fjord-update-99" {
		t.Fatalf("app-only restore payload = %+v", got)
	}
	if !strings.Contains(out, "stayed up") {
		t.Errorf("app-only output = %q", out)
	}
}

func TestCLIValidateOffline(t *testing.T) {
	// Ensure zero daemon connection is required.
	t.Setenv("FJORD_SOCKET", filepath.Join(t.TempDir(), "does-not-exist.sock"))
	t.Setenv("FJORD_URL", "http://127.0.0.1:1")

	dir := t.TempDir()
	validYAML := filepath.Join(dir, "compose.yaml")
	invalidYAML := filepath.Join(dir, "bad.yaml")
	validCat := filepath.Join(dir, "catalog.json")
	invalidCat := filepath.Join(dir, "bad-catalog.json")

	if err := os.WriteFile(validYAML, []byte(`name: radarr
services:
  radarr:
    image: ghcr.io/example/radarr:latest
x-fjord:
  version: "0.1"
  info:
    id: radarr
    name: Radarr
    description: Movie manager
    category: Media
    class: service
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invalidYAML, []byte(`x-fjord:
  version: "0.1"
  info:
    id: radarr
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(validCat, []byte(`{
  "catalog_name": "Test",
  "fjord_version": "0.1",
  "maintainer": "https://example.com",
  "generated": "2026-05-01T00:00:00Z",
  "apps": [
    {
      "id": "radarr",
      "name": "Radarr",
      "category": "Media",
      "class": "service",
      "manifest_url": "manifests/radarr.yaml",
      "variants": [
        {
          "id": "latest",
          "label": "Latest",
          "image": "ghcr.io/example/radarr:latest"
        }
      ]
    }
  ]
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invalidCat, []byte(`{"catalog_name": "Test"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := runCLI(append([]string{"fjord"}, args...), strings.NewReader(""), &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	// Valid YAML manifest
	code, out, errStr := run("validate", validYAML)
	if code != 0 || !strings.Contains(out, "valid manifest") {
		t.Fatalf("validate validYAML failed: code=%d out=%q err=%q", code, out, errStr)
	}

	// Invalid YAML manifest with --json
	code, out, errStr = run("validate", invalidYAML, "--json")
	if code == 0 || errStr != "" {
		t.Fatalf("validate invalidYAML --json: code=%d out=%q err=%q", code, out, errStr)
	}
	var res validateResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Valid || res.Kind != "manifest" || res.Error == "" {
		t.Fatalf("validate invalidYAML --json body = %q (err=%v)", out, err)
	}

	// Valid JSON catalog with --json
	code, out, errStr = run("validate", validCat, "--json")
	if code != 0 {
		t.Fatalf("validate validCat --json failed: code=%d err=%q", code, errStr)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || !res.Valid || res.Kind != "catalog" {
		t.Fatalf("validate validCat --json body = %q (err=%v)", out, err)
	}

	// Invalid JSON catalog
	code, _, errStr = run("validate", invalidCat)
	if code == 0 || !strings.Contains(errStr, "catalog") {
		t.Fatalf("validate invalidCat should fail: code=%d err=%q", code, errStr)
	}
}
