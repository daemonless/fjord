package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBrowseListRejectsNullAndControlBytes(t *testing.T) {
	srv := &server{fjordRoot: t.TempDir()}
	for _, bad := range []string{"/etc\x00", "/etc\x00/passwd", "/tmp/\nfoo", "/tmp/\tfoo", "/tmp/\rfoo", "/tmp/\x7ffoo"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/browse?path="+url.QueryEscape(bad), nil)
		srv.browseList(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("browseList(%q): status = %d, want 400 (body=%q)", bad, rec.Code, rec.Body.String())
		}
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "media"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/browse?path="+url.QueryEscape(dir), nil)
	srv.browseList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("browseList(valid): status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
}

func TestBrowseMkdirRejectsNullAndControlBytes(t *testing.T) {
	srv := &server{fjordRoot: t.TempDir()}
	cases := []struct {
		name string
		path string
		dir  string
	}{
		{"null in path", "/tmp\x00", "ok"},
		{"newline in path", "/tmp\n", "ok"},
		{"tab in path", "/tmp\t", "ok"},
		{"del in path", "/tmp\x7f", "ok"},
		{"null in name", srv.fjordRoot, "ok\x00"},
		{"newline in name", srv.fjordRoot, "ok\n"},
		{"cr in name", srv.fjordRoot, "ok\r"},
		{"tab in name", srv.fjordRoot, "ok\t"},
		{"del in name", srv.fjordRoot, "ok\x7f"},
	}
	for _, tc := range cases {
		body, err := json.Marshal(map[string]string{"path": tc.path, "name": tc.dir})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/browse", strings.NewReader(string(body)))
		srv.browseMkdir(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (body=%q)", tc.name, rec.Code, rec.Body.String())
		}
	}
}

func TestBrowseSystemRootUsrHomeSymlinkAndStepUp(t *testing.T) {
	// FreeBSD /usr/home is allowed while other /usr subdirs remain blocked.
	if sys := blockedBrowseSystemRoot("/usr/home/alice/media"); sys != "" {
		t.Fatalf("blockedBrowseSystemRoot(/usr/home/alice/media) = %q, want empty", sys)
	}
	if sys := blockedBrowseSystemRoot("/usr/local/etc"); sys != "/usr" {
		t.Fatalf("blockedBrowseSystemRoot(/usr/local/etc) = %q, want /usr", sys)
	}

	// Symlink pointing into /etc is blocked even if lexical path looks benign.
	base := t.TempDir()
	link := filepath.Join(base, "mntlink")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	srv := &server{fjordRoot: filepath.Join(t.TempDir(), "fjord")}
	body, _ := json.Marshal(map[string]string{"path": link, "name": "evil"})
	rec := httptest.NewRecorder()
	srv.browseMkdir(rec, httptest.NewRequest(http.MethodPost, "/api/browse", strings.NewReader(string(body))))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("symlink to /etc mkdir: status = %d, want 403 (body=%q)", rec.Code, rec.Body.String())
	}

	// Unmanaged POST /api/browse requires step-up when RequireStepUp is enabled.
	stepSrv, h, now := newStepUpTestServer(t, "", "")
	cookie := setupAccount(t, stepSrv.auth, h)
	enableStepUp(t, h, cookie)
	backdateStepUp(t, stepSrv.auth, cookie, now.Add(-61*time.Minute))

	unmanagedDir := filepath.Join(t.TempDir(), "unmanaged")
	if err := os.MkdirAll(unmanagedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Avoid /tmp blockedBrowseRoots by testing directly via browseMkdir with a path
	// outside /tmp: /mnt would fail permission on unprivileged test hosts, so check
	// that managed storage succeeds without step-up while a symlink-free unmanaged
	// path under /usr/home (nonexistent) hits step-up before MkdirOwned.
	unmanagedReq, _ := json.Marshal(map[string]string{"path": "/usr/home", "name": "fjord-stepup-test"})
	recStep := httptest.NewRecorder()
	reqStep := httptest.NewRequest(http.MethodPost, "/api/browse", strings.NewReader(string(unmanagedReq)))
	reqStep.Header.Set("Cookie", cookie)
	stepSrv.browseMkdir(recStep, reqStep)
	assertStepUpRequired(t, recStep)
}
