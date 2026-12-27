package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func dirIDs(list []directoryCatalog) []string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, e.ID)
	}
	return out
}

func TestCatalogDirectoryFetchAndFilter(t *testing.T) {
	var hits atomic.Int32
	var fail atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "upstream down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"version": "1",
			"catalogs": [
				{
					"id": "first",
					"name": "First Catalog",
					"description": "Multi-OS catalog.",
					"url": "https://example.test/v1/first/catalog.json",
					"os": ["freebsd", "linux"],
					"engines": ["podman", "appjail"]
				},
				{
					"name": "Second Catalog",
					"description": "FreeBSD community catalog.",
					"url": "https://example.test/v1/second/",
					"os": ["freebsd"],
					"engines": ["appjail"]
				},
				{
					"id": "third",
					"name": "Third Catalog",
					"url": "https://example.test/v1/third",
					"os": ["linux"],
					"engines": ["podman"]
				},
				{
					"id": "bad",
					"name": "Bad URL",
					"url": "ftp://example.test/bad"
				}
			]
		}`))
	}))
	defer ts.Close()

	now := time.Unix(1_700_000_000, 0)
	cache := catalogDirCache{
		url:    ts.URL,
		client: ts.Client(),
		nowFn:  func() time.Time { return now },
	}

	fb := cache.list(context.Background(), "freebsd")
	if !slices.Equal(dirIDs(fb), []string{"first", "second-catalog"}) {
		t.Fatalf("freebsd entries = %v, want [first second-catalog]", dirIDs(fb))
	}
	if fb[0].URL != "https://example.test/v1/first" || fb[1].URL != "https://example.test/v1/second" {
		t.Fatalf("normalized URLs = %q, %q", fb[0].URL, fb[1].URL)
	}

	// Within TTL, Linux query reuses the cached directory without another fetch.
	lx := cache.list(context.Background(), "linux")
	if !slices.Equal(dirIDs(lx), []string{"first", "third"}) {
		t.Fatalf("linux entries = %v, want [first third]", dirIDs(lx))
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits within TTL = %d, want 1", got)
	}

	// After TTL expiry, an upstream outage serves the stale cached entries.
	fail.Store(true)
	now = now.Add(catalogDirTTL + time.Minute)
	stale := cache.list(context.Background(), "freebsd")
	if !slices.Equal(dirIDs(stale), []string{"first", "second-catalog"}) {
		t.Fatalf("stale entries = %v", dirIDs(stale))
	}
}

func TestCatalogDirectoryFallbackAndDisable(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer ts.Close()

	offline := catalogDirCache{url: ts.URL, client: ts.Client()}
	got := offline.list(context.Background(), "freebsd")
	if !slices.Equal(dirIDs(got), []string{"daemonless", "bases-freebsd"}) {
		t.Fatalf("offline freebsd fallback = %v, want [daemonless bases-freebsd]", dirIDs(got))
	}

	disabled := catalogDirCache{url: "none"}
	if empty := disabled.list(context.Background(), "freebsd"); len(empty) != 0 {
		t.Fatalf("disabled directory returned %v, want empty", empty)
	}
}

func TestCatalogDirectoryHandler(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"id":"community","name":"Community","url":"https://example.test/v1/community"}]`))
	}))
	defer ts.Close()

	srv := &server{}
	srv.catalogDir.url = ts.URL
	srv.catalogDir.client = ts.Client()
	mux := http.NewServeMux()
	srv.routes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/catalogs/directory", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/catalogs/directory = %d: %s", rec.Code, rec.Body.String())
	}
	var out []directoryCatalog
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dirIDs(out), []string{"community"}) {
		t.Fatalf("handler entries = %v, want [community]", dirIDs(out))
	}
}

func TestCatalogDirectoryClientReuseAndRedirectGuard(t *testing.T) {
	var cache catalogDirCache
	c1 := cache.httpClient()
	c2 := cache.httpClient()
	if c1 == nil || c1 != c2 {
		t.Fatalf("httpClient() did not reuse shared client: %p vs %p", c1, c2)
	}

	var httpTargetHits atomic.Int32
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpTargetHits.Add(1)
		w.Write([]byte(`[]`))
	}))
	defer httpTarget.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpTarget.URL, http.StatusFound)
	}))
	defer tlsSrv.Close()

	// Reuse the redirect-guarded client with the test TLS server's transport.
	c1.Transport = tlsSrv.Client().Transport
	_, err := fetchCatalogDirectory(context.Background(), c1, tlsSrv.URL)
	if err == nil || !strings.Contains(err.Error(), "refusing redirect from https to non-https") {
		t.Fatalf("https->http redirect err = %v, want downgrade refusal", err)
	}
	if got := httpTargetHits.Load(); got != 0 {
		t.Fatalf("http downgrade target was contacted %d times, want 0", got)
	}

	// Redirect chains of 10 or more hops are rejected.
	var loopSrv *httptest.Server
	loopSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, loopSrv.URL, http.StatusFound)
	}))
	defer loopSrv.Close()

	loopClient := newCatalogDirHTTPClient()
	_, err = fetchCatalogDirectory(context.Background(), loopClient, loopSrv.URL)
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("redirect loop err = %v, want stopped after 10 redirects", err)
	}
}
