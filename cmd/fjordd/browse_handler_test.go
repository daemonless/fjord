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
