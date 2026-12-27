package catalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAppEntryEnforcesMinCatalogVersion(t *testing.T) {
	dir := t.TempDir()
	writeSource := func(srcID, catalogJSON string, manifests map[string]string) {
		t.Helper()
		srcDir := filepath.Join(dir, srcID)
		if err := os.MkdirAll(filepath.Join(srcDir, "manifests"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "catalog.json"), []byte(catalogJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		for appID, body := range manifests {
			if err := os.WriteFile(filepath.Join(srcDir, "manifests", appID+".yaml"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	writeSource("primary", `{
		"apps": [
			{"id": "future-only", "name": "Future Only", "image": "ghcr.io/a/future", "min_catalog_version": "0.3"},
			{"id": "shared", "name": "Shared Future", "image": "ghcr.io/a/shared", "min_catalog_version": "0.3"},
			{"id": "supported", "name": "Supported", "image": "ghcr.io/a/supported", "min_catalog_version": "0.2"}
		]
	}`, map[string]string{
		"future-only": "name: future-only\n",
		"shared":      "name: shared-from-primary\n",
		"supported":   "name: supported\n",
	})
	writeSource("fallback", `{
		"apps": [
			{"id": "shared", "name": "Shared Compat", "image": "ghcr.io/b/shared", "min_catalog_version": "0.1"}
		]
	}`, map[string]string{
		"shared": "name: shared-from-fallback\n",
	})

	c := New(dir, []Source{
		{ID: "primary", Name: "Primary"},
		{ID: "fallback", Name: "Fallback"},
	})
	ctx := context.Background()

	// Explicit source with unsupported min_catalog_version is rejected.
	if _, _, err := c.AppEntry(ctx, "primary", "future-only"); !errors.Is(err, ErrUnsupportedCatalogVersion) {
		t.Fatalf("AppEntry(primary, future-only) err = %v, want ErrUnsupportedCatalogVersion", err)
	}

	// Unscoped lookup must not fall through to raw manifest fetch for an unsupported entry.
	if _, _, err := c.AppEntry(ctx, "", "future-only"); !errors.Is(err, ErrUnsupportedCatalogVersion) {
		t.Fatalf("AppEntry(\"\", future-only) err = %v, want ErrUnsupportedCatalogVersion", err)
	}

	// Unscoped lookup skips an unsupported higher-priority entry and resolves the compatible fallback.
	entry, raw, err := c.AppEntry(ctx, "", "shared")
	if err != nil {
		t.Fatalf("AppEntry(\"\", shared) unexpected error: %v", err)
	}
	if entry.Image != "ghcr.io/b/shared" || string(raw) != "name: shared-from-fallback\n" {
		t.Fatalf("AppEntry(\"\", shared) = (%+v, %q), want fallback", entry, string(raw))
	}

	// Explicit lookup on the unsupported source still fails even when fallback is compatible.
	if _, _, err := c.AppEntry(ctx, "primary", "shared"); !errors.Is(err, ErrUnsupportedCatalogVersion) {
		t.Fatalf("AppEntry(primary, shared) err = %v, want ErrUnsupportedCatalogVersion", err)
	}

	// Supported min_catalog_version succeeds.
	entry, _, err = c.AppEntry(ctx, "primary", "supported")
	if err != nil {
		t.Fatalf("AppEntry(primary, supported) unexpected error: %v", err)
	}
	if entry.Image != "ghcr.io/a/supported" {
		t.Fatalf("AppEntry(primary, supported).Image = %q, want ghcr.io/a/supported", entry.Image)
	}
}

func TestFetchSourceAcceptsBasesCatalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bases/catalog.json":
			w.Write([]byte(`{
				"catalog_name": "FreeBSD Bases",
				"fjord_version": "0.1",
				"kind": "bases",
				"maintainer": "https://daemonless.io",
				"os": ["freebsd"],
				"generated": "2026-12-27T00:00:00Z",
				"bases": [
					{"id": "base-rcd", "name": "base-rcd", "repo": "ghcr.io/daemonless/base-rcd", "default_tag": "15", "tags": ["15", "15-pkg"]}
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	src := Source{ID: "bases-freebsd", Name: "FreeBSD Bases", URL: srv.URL + "/bases"}
	c := New(dir, nil)

	if err := c.StageSource(context.Background(), src); err != nil {
		t.Fatalf("StageSource(bases catalog) failed: %v", err)
	}
	c.SetSources([]Source{src})
	if got := c.BaseCount("bases-freebsd"); got != 1 {
		t.Fatalf("BaseCount = %d, want 1", got)
	}
	if got := c.SourceKind("bases-freebsd"); got != "bases" {
		t.Fatalf("SourceKind = %q, want bases", got)
	}
	bases := c.Bases(nil)
	if len(bases) != 1 || bases[0].Repo != "ghcr.io/daemonless/base-rcd" {
		t.Fatalf("Bases() = %+v, want [base-rcd]", bases)
	}
}

func TestAppImageForAndAppIconPathForScoping(t *testing.T) {
	dir := t.TempDir()
	writeCat := func(sub, catalogJSON string, icons map[string]string) {
		t.Helper()
		base := dir
		if sub != "" {
			base = filepath.Join(dir, sub)
		}
		if err := os.MkdirAll(filepath.Join(base, "icons"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "catalog.json"), []byte(catalogJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		for name, body := range icons {
			if err := os.WriteFile(filepath.Join(base, "icons", name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	writeCat("cat-a", `{"apps":[
		{"id":"jellyfin","image":"ghcr.io/daemonless/jellyfin"},
		{"id":"only-a","image":"ghcr.io/daemonless/only-a"}
	]}`, map[string]string{
		"jellyfin.svg": "<svg>a</svg>",
		"only-a.svg":   "<svg>only-a</svg>",
	})
	writeCat("cat-b", `{"apps":[
		{"id":"jellyfin","image":"lscr.io/linuxserver/jellyfin"}
	]}`, map[string]string{
		"jellyfin.png": "png-b",
	})
	writeCat("", `{"apps":[
		{"id":"jellyfin","image":"localhost/local/jellyfin"}
	]}`, map[string]string{
		"jellyfin.svg": "<svg>local</svg>",
	})

	c := New(dir, []Source{
		{ID: "cat-a", Name: "Cat A"},
		{ID: "cat-b", Name: "Cat B"},
	})

	if got := c.AppImageFor("cat-b", "jellyfin"); got != "lscr.io/linuxserver/jellyfin" {
		t.Fatalf("AppImageFor(cat-b, jellyfin) = %q, want lscr.io/linuxserver/jellyfin", got)
	}
	if got := c.AppImageFor("cat-a", "jellyfin"); got != "ghcr.io/daemonless/jellyfin" {
		t.Fatalf("AppImageFor(cat-a, jellyfin) = %q, want ghcr.io/daemonless/jellyfin", got)
	}
	if got := c.AppImageFor(LocalID, "jellyfin"); got != "localhost/local/jellyfin" {
		t.Fatalf("AppImageFor(local, jellyfin) = %q, want localhost/local/jellyfin", got)
	}
	// Missing app in an existing origin catalog must not cross-contaminate from another catalog.
	if got := c.AppImageFor("cat-b", "only-a"); got != "" {
		t.Fatalf("AppImageFor(cat-b, only-a) = %q, want empty", got)
	}
	// Unscoped lookup follows source priority order.
	if got := c.AppImage("jellyfin"); got != "ghcr.io/daemonless/jellyfin" {
		t.Fatalf("AppImage(jellyfin) = %q, want ghcr.io/daemonless/jellyfin", got)
	}
	// Removed/unknown catalog falls back cleanly.
	if got := c.AppImageFor("removed-cat", "only-a"); got != "ghcr.io/daemonless/only-a" {
		t.Fatalf("AppImageFor(removed-cat, only-a) = %q, want ghcr.io/daemonless/only-a", got)
	}

	wantIconB := filepath.Join(dir, "cat-b", "icons", "jellyfin.png")
	if got := c.AppIconPathFor("cat-b", "jellyfin"); got != wantIconB {
		t.Fatalf("AppIconPathFor(cat-b, jellyfin) = %q, want %q", got, wantIconB)
	}
	if got := c.AppIconPathFor("cat-b", "only-a"); got != "" {
		t.Fatalf("AppIconPathFor(cat-b, only-a) = %q, want empty", got)
	}
	wantIconLocal := filepath.Join(dir, "icons", "jellyfin.svg")
	if got := c.AppIconPathFor(LocalID, "jellyfin"); got != wantIconLocal {
		t.Fatalf("AppIconPathFor(local, jellyfin) = %q, want %q", got, wantIconLocal)
	}
}
