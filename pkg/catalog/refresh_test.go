package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNormalizeSourceURL(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"  https://example.org/central/v1/AppJail/catalog.json  ", "https://example.org/central/v1/AppJail"},
		{"https://example.org/central/v1/AppJail/catalog.json/", "https://example.org/central/v1/AppJail"},
		{"https://example.org/central/v1/AppJail/CATALOG.JSON", "https://example.org/central/v1/AppJail"},
		{"https://example.org/catalog.json", "https://example.org"},
		{"https://catalog.json/", "https://catalog.json"},
		{"https://example.org/v1/main///", "https://example.org/v1/main"},
	}
	for _, tc := range cases {
		if got := NormalizeSourceURL(tc.in); got != tc.want {
			t.Errorf("NormalizeSourceURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRefreshOneDoesNotBlockConcurrentReads(t *testing.T) {
	inIconFetch := make(chan struct{})
	releaseIcons := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog.json":
			w.Write([]byte(`{"icon":"icon.svg","apps":[{"id":"alpha","name":"Alpha","icon":"icons/alpha.svg","image":"ghcr.io/example/alpha"}]}`))
		case "/icon.svg", "/icons/alpha.svg":
			select {
			case inIconFetch <- struct{}{}:
			default:
			}
			<-releaseIcons
			w.Write([]byte(`<svg/>`))
		case "/manifests/seed.yaml":
			w.Write([]byte("name: seed\nservices:\n  seed:\n    image: ghcr.io/example/seed:latest\nx-fjord:\n  version: \"0.1\"\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	src := Source{ID: "main", Name: "Main", URL: srv.URL}
	c := New(dir, []Source{src})

	// Seed an initial cached catalog and manifest so readers have live data.
	seedDir := filepath.Join(dir, "main", "manifests")
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main", "catalog.json"), []byte(`{"apps":[{"id":"seed","name":"Seed","image":"ghcr.io/example/seed"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "seed.yaml"), []byte("name: seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	refreshErr := make(chan error, 1)
	go func() {
		refreshErr <- c.RefreshOne(context.Background(), "main")
	}()

	select {
	case <-inIconFetch:
	case <-time.After(3 * time.Second):
		t.Fatal("RefreshOne did not reach icon download")
	}

	// While RefreshOne is blocked downloading icons, Merged, AppEntry, and
	// AppImage must answer immediately without waiting on the write lock.
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		if _, err := c.Merged(); err != nil {
			t.Errorf("Merged during icon download: %v", err)
		}
		if _, _, err := c.AppEntry(context.Background(), "main", "seed"); err != nil {
			t.Errorf("AppEntry during icon download: %v", err)
		}
		if got := c.AppImage("seed"); got != "ghcr.io/example/seed" {
			t.Errorf("AppImage during icon download = %q", got)
		}
	}()

	select {
	case <-readDone:
	case <-time.After(500 * time.Millisecond):
		close(releaseIcons)
		t.Fatal("catalog readers blocked while RefreshOne downloaded icons")
	}

	close(releaseIcons)
	if err := <-refreshErr; err != nil {
		t.Fatalf("RefreshOne: %v", err)
	}
	if got := c.AppCount("main"); got != 1 {
		t.Errorf("AppCount = %d, want 1", got)
	}
	if got := c.CatalogIcon("main"); got != "/catalog/main/icon.svg" {
		t.Errorf("CatalogIcon = %q, want /catalog/main/icon.svg", got)
	}
}

func TestRefreshOneSkipsCommitWhenSourceRemovedMidFetch(t *testing.T) {
	inIconFetch := make(chan struct{})
	releaseIcons := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog.json":
			w.Write([]byte(`{"apps":[{"id":"alpha","name":"Alpha","icon":"icons/alpha.svg"}]}`))
		case "/icons/alpha.svg":
			close(inIconFetch)
			<-releaseIcons
			w.Write([]byte(`<svg/>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	c := New(dir, []Source{{ID: "gone", Name: "Gone", URL: srv.URL}})

	done := make(chan error, 1)
	go func() {
		done <- c.RefreshOne(context.Background(), "gone")
	}()

	<-inIconFetch
	c.SetSources(nil)
	if err := c.RemoveSourceFiles("gone"); err != nil {
		t.Fatal(err)
	}
	close(releaseIcons)
	if err := <-done; err != nil {
		t.Fatalf("RefreshOne: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "gone")); !os.IsNotExist(err) {
		t.Errorf("removed catalog directory recreated on disk: err=%v", err)
	}
}

func TestStageSourceRejectsInvalidDocumentWithoutTouchingDisk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/notjson/catalog.json":
			w.Write([]byte("<html>not json</html>"))
		case "/noapps/catalog.json":
			w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	c := New(dir, nil)

	for _, sub := range []string{"/missing", "/notjson", "/noapps"} {
		err := c.StageSource(context.Background(), Source{ID: "bad", Name: "Bad", URL: srv.URL + sub})
		if err == nil {
			t.Errorf("StageSource(%s) succeeded, want error", sub)
		}
		if sub == "/noapps" && !strings.Contains(err.Error(), "missing apps list") {
			t.Errorf("StageSource(/noapps) error = %v, want missing apps list", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "bad")); !os.IsNotExist(statErr) {
			t.Errorf("StageSource(%s) wrote files on failure: %v", sub, statErr)
		}
	}
}
