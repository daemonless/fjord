package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/registry"
)

// handleCatalogFiles serves the merged store document, cached icons, and
// lazily fetched per-source manifests:
//
//	/catalog/catalog.json                 merged doc, apps tagged by source
//	/catalog/<src>/manifests/<app>.yaml   lazy fetch+cache from that source
//	/catalog/manifests/<app>.yaml         local-seed manifest (cache-only)
//	everything else                       static cache files (icons)
func (s *server) handleCatalogFiles(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/catalog/")
	if rel == "catalog.json" {
		b, err := s.cat.Merged()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		// Never cache the merged doc: it's cheap to rebuild and a stale copy
		// pins clients to old manifest_urls (source-less, pre-multi-catalog),
		// which then 404 on install.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
		return
	}
	// Catalog assets (icons, manifests) can change in place on a refresh while
	// keeping the same URL, so make the browser revalidate rather than serve a
	// heuristically-"fresh" stale copy (ServeFile's Last-Modified makes the
	// revalidation a cheap 304). Without this a changed icon.svg never shows.
	w.Header().Set("Cache-Control", "no-cache")
	// Icons come from third-party catalogs; an SVG opened directly would run
	// its scripts same-origin. Sandbox it and forbid type sniffing.
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if parts := strings.Split(rel, "/"); len(parts) == 3 && parts[1] == "manifests" {
		b, err := s.cat.Manifest(r.Context(), parts[0], strings.TrimSuffix(parts[2], ".yaml"))
		if err != nil {
			http.Error(w, "manifest not found", 404)
			return
		}
		w.Header().Set("Content-Type", "text/yaml")
		w.Write(b)
		return
	}
	if id, ok := strings.CutPrefix(rel, "manifests/"); ok {
		// Legacy source-less path: resolve across all catalogs so a stale
		// catalog.json (cached before manifest_urls carried a source segment)
		// still installs.
		b, err := s.cat.ManifestAny(r.Context(), strings.TrimSuffix(id, ".yaml"))
		if err != nil {
			http.Error(w, "manifest not found", 404)
			return
		}
		w.Header().Set("Content-Type", "text/yaml")
		w.Write(b)
		return
	}
	// Legacy source-less icon path (stale catalog.json): resolve across
	// sources so a browser holding old icon paths still renders them.
	if file, ok := strings.CutPrefix(rel, "icons/"); ok {
		if p := s.cat.LegacyIconPath(file); p != "" {
			http.ServeFile(w, r, p)
			return
		}
	}
	http.ServeFile(w, r, s.cat.FilePath(rel))
}

// handleCatalogRefresh re-pulls every configured catalog + icons.
func (s *server) handleCatalogRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	if err := s.cat.RefreshAll(ctx); err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"refreshed"}`))
}

// handleRegistryVersions lists an image's published versions grouped into
// release trains (auto-discovered from the tags), so the wizard can offer
// train + version. Cached per image (registry.TrainsTTL): every wizard open
// would otherwise be a fresh anonymous tags/list call against ghcr's per-IP limit.
func (s *server) handleRegistryVersions(w http.ResponseWriter, r *http.Request) {
	image := r.URL.Query().Get("image")
	if image == "" {
		http.Error(w, "image query param required", 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	trains, err := registry.CachedTrains(ctx, image, s.schemeFor(registry.Repo(image)))
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(trains)
}

// handleRegistryRolling answers what a rolling channel tag actually resolves
// to right now: GET /api/registry/rolling?image=…&train=….
//
// A rolling install deploys the channel TAG, but the wizard was reporting the
// newest pin in that channel's list, and the two can disagree. tailscale's
// "latest" train held one pin, 1.92.3 -- a bare tag left over from the scheme
// the image used before it moved to pkg variants -- while the latest tag
// itself is an alias of pkg and resolves to 1.102.4. The summary named a
// version the install would not have produced.
//
// Answered by digest rather than by label: the pin that shares the channel
// tag's digest IS what the channel currently is, with no parsing and no
// trusting a version string. Empty when nothing matches, which the UI shows as
// the channel name rather than inventing a number.
func (s *server) handleRegistryRolling(w http.ResponseWriter, r *http.Request) {
	image, train := r.URL.Query().Get("image"), r.URL.Query().Get("train")
	if image == "" || train == "" {
		http.Error(w, "image and train query params required", 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	out := map[string]string{"version": ""}
	trains, err := registry.CachedTrains(ctx, image, s.schemeFor(registry.Repo(image)))
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	pins := trains[train]
	if len(pins) > 0 {
		if want, err := registry.Digest(ctx, image+":"+train); err == nil && want != "" {
			// Only the newest. A channel that has moved on from its whole pin
			// list is the case worth catching, and walking every pin would
			// cost a round trip each to learn the same thing.
			if got, err := registry.Digest(ctx, image+":"+pins[0].Tag); err == nil && got == want {
				out["version"] = pins[0].Version
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// handleRegistryPlatforms answers what one tag is built for and whether that
// includes this host: GET /api/registry/platforms?image=…&tag=…. The version
// pickers ask for the tag picked, so "no build for arm64" is said before the
// install or update, not by a container that cannot start.
func (s *server) handleRegistryPlatforms(w http.ResponseWriter, r *http.Request) {
	image, tag := r.URL.Query().Get("image"), r.URL.Query().Get("tag")
	if image == "" || tag == "" {
		http.Error(w, "image and tag query params required", 400)
		return
	}
	eng := strings.TrimSpace(r.URL.Query().Get("engine"))
	if eng == "" {
		eng = s.defaultEngine()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	ps, err := s.platformsOf(ctx, image, tag)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	allowed := s.allowedPlatforms(eng)
	runsHere := registry.RunsOn(ps, allowed)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"platforms":   ps,
		"host":        s.hostPlatform(),
		"runsHere":    runsHere,
		"linuxCompat": s.isLinuxCompatPlatforms(ps, allowed),
	})
}

// platformsOf is the registry lookup behind the platform checks, swapped in
// tests.
func (s *server) platformsOf(ctx context.Context, image, tag string) ([]string, error) {
	if s.platformsFn != nil {
		return s.platformsFn(ctx, image, tag)
	}
	return registry.CachedPlatforms(ctx, image, tag)
}

// noBuildHere is the refusal for a tag with no build for this host, or "" when
// it has one -- or when the registry cannot say: a hiccup must not block a
// version change, the engine checks the pulled image again anyway.
func (s *server) noBuildHere(ctx context.Context, image, tag string) string {
	return s.noBuildHereOn(ctx, image, tag, "")
}

// noBuildHereOn is noBuildHere scoped to eng's supported platforms.
func (s *server) noBuildHereOn(ctx context.Context, image, tag, eng string) string {
	ps, err := s.platformsOf(ctx, image, tag)
	allowed := s.allowedPlatforms(eng)
	if err != nil || registry.RunsOn(ps, allowed) {
		return ""
	}
	if s.linuxContainersEnabled() && !s.engineSupportsLinuxCompat(eng) && registry.RunsOn(ps, []string{"linux/" + s.effectiveArch()}) {
		return fmt.Sprintf("%s:%s requires Linux compatibility -- %s only runs native %s images",
			image, tag, cmp.Or(eng, s.defaultEngine()), s.hostPlatform())
	}
	return fmt.Sprintf("%s:%s has no build for this host (%s) -- it is built for %s",
		image, tag, s.hostPlatform(), strings.Join(ps, ", "))
}
