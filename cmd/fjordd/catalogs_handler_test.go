package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/catalog"
)

func TestHandleCatalogsValidatesBeforeSavingAndNormalizesURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/AppJail/catalog.json":
			w.Write([]byte(`{"icon":"icon.png","apps":[{"id":"miniflux","name":"Miniflux"}]}`))
		case "/v1/AppJail/icon.png":
			w.Write([]byte("png"))
		case "/not-a-catalog/catalog.json":
			w.Write([]byte(`{"hello":"world"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	s := &server{
		fjordRoot: root,
		cat:       catalog.New(filepath.Join(root, "catalog"), nil),
	}

	post := func(name, u string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"name": name, "url": u})
		req := httptest.NewRequest(http.MethodPost, "/api/catalogs", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		s.handleCatalogs(rec, req)
		return rec
	}

	// 1. Typo / 404 URL must fail without persisting to settings or memory.
	if rec := post("Typo", srv.URL+"/v1/typo"); rec.Code != http.StatusBadGateway {
		t.Fatalf("404 add: status %d (%s), want 502", rec.Code, rec.Body.String())
	}
	if got := len(s.cat.Sources()); got != 0 {
		t.Fatalf("sources after 404 add = %d, want 0", got)
	}
	if got := len(loadSettings(root).Catalogs); got != 0 {
		t.Fatalf("saved catalogs after 404 add = %d, want 0", got)
	}

	// 2. Non-catalog JSON lacking an "apps" list must also be rejected cleanly.
	if rec := post("WrongJSON", srv.URL+"/not-a-catalog"); rec.Code != http.StatusBadGateway {
		t.Fatalf("non-catalog JSON add: status %d (%s), want 502", rec.Code, rec.Body.String())
	}
	if got := len(s.cat.Sources()); got != 0 {
		t.Fatalf("sources after non-catalog add = %d, want 0", got)
	}

	// 3. Direct .../catalog.json URL strips /catalog.json, validates, and saves.
	rec := post("AppJail Makejails", srv.URL+"/v1/AppJail/catalog.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid /catalog.json add: status %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var info catalogInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	wantURL := srv.URL + "/v1/AppJail"
	if info.URL != wantURL || info.Apps != 1 || !info.Enabled {
		t.Errorf("added info = %+v, want URL=%q Apps=1 Enabled=true", info, wantURL)
	}
	saved := loadSettings(root).Catalogs
	if len(saved) != 1 || saved[0].URL != wantURL {
		t.Errorf("saved catalogs = %+v, want 1 entry with URL %q", saved, wantURL)
	}

	// 4. Duplicate URL under another name is refused with 409.
	dup := post("Second Copy", wantURL+"/")
	if dup.Code != http.StatusConflict || !strings.Contains(dup.Body.String(), "already configured") {
		t.Errorf("duplicate URL: status %d (%s), want 409 already configured", dup.Code, dup.Body.String())
	}
}
