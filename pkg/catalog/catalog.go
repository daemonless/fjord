// Package catalog manages the app store's sources: multiple named catalogs
// (each a base URL serving catalog.json + icons/ + manifests/), fetched and
// cached per-source under the fjord root, then merged into one store document
// with every app tagged by its origin catalog. A hand-seeded catalog at the
// cache root (the pre-multi-catalog layout) is honored as a built-in "local"
// source, so offline installs keep working with zero configuration.
//
// Fetched catalog.json files are stored byte-for-byte as published -- all
// rewriting (icon paths, manifest URLs, origin tags) happens at merge time on
// generic maps, so fields this package doesn't know about pass through intact.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LocalID is the reserved source id for a hand-seeded catalog at the cache
// root. It has no URL: nothing to refresh, deletion means removing the files.
const LocalID = "local"

// SupportedCatalogVersion is the highest catalog/manifest schema version this
// fjord binary understands. Catalog entries with a higher min_catalog_version
// are hidden from the store instead of failing at install time.
const SupportedCatalogVersion = "0.2"

// ErrUnsupportedCatalogVersion is returned when a catalog entry declares a
// min_catalog_version newer than SupportedCatalogVersion.
var ErrUnsupportedCatalogVersion = errors.New("unsupported catalog version")

// CatalogVersionSupported reports whether this fjord binary satisfies an
// entry's min_catalog_version (empty means 0.1 and is always supported).
func CatalogVersionSupported(minVer string) bool {
	s := strings.TrimSpace(minVer)
	if s == "" {
		return true
	}
	reqMaj, reqMin, ok := parseCatalogVersion(s)
	if !ok {
		return false
	}
	supMaj, supMin, ok := parseCatalogVersion(SupportedCatalogVersion)
	if !ok {
		return false
	}
	if reqMaj != supMaj {
		return reqMaj < supMaj
	}
	return reqMin <= supMin
}

func parseCatalogVersion(v string) (int, int, bool) {
	parts := strings.Split(v, ".")
	if len(parts) != 2 {
		return 0, 0, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || maj < 0 || min < 0 {
		return 0, 0, false
	}
	return maj, min, true
}

// Source is one configured catalog: a base URL under which catalog.json,
// icons/<id>.<ext> and manifests/<id>.yaml are published.
type Source struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Disabled bool   `json:"disabled,omitempty"` // configured but excluded from the store
}

// Cache fetches + stores every source's catalog under dir/<source-id>/.
type Cache struct {
	dir    string
	client *http.Client
	mu     sync.RWMutex // refreshes take the write lock; Merged/manifest reads the read lock

	srcMu   sync.RWMutex
	sources []Source

	// RunsOn reports whether images for these OSes (OCI names: "linux",
	// "freebsd") can run on this host; nil keeps everything. An entry names
	// its OS, or its catalog does for all of them; one naming none is kept.
	RunsOn func(os []string) bool
}

func New(dir string, sources []Source) *Cache {
	return &Cache{
		dir:     dir,
		sources: append([]Source(nil), sources...),
		client: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
					return errors.New("refusing redirect from https to non-https URL")
				}
				return nil
			},
		},
	}
}

// categoryAliases collapses obvious synonym, singular/plural, and word-order
// variants across third-party catalogs into one store category label.
var categoryAliases = map[string]string{
	"ai":                      "AI",
	"artificial intelligence": "AI",
	"backups":                 "Backup",
	"book":                    "Books",
	"dashboards":              "Dashboard",
	"database":                "Databases",
	"dev tools":               "Development",
	"developer tools":         "Development",
	"downloader":              "Downloaders",
	"game":                    "Games",
	"media & photos":          "Photos & Media",
	"media and photos":        "Photos & Media",
	"media automation":        "Media Management",
	"media server":            "Media Servers",
	"networking":              "Network",
	"password managers":       "Password Manager",
	"photo":                   "Photos",
	"photos and media":        "Photos & Media",
	"productivity & docs":     "Productivity",
	"productivity and docs":   "Productivity",
	"utility":                 "Utilities",
}

// NormalizeCategory trims extra whitespace and maps obvious cross-catalog
// category aliases to one canonical label while preserving unknown labels.
func NormalizeCategory(raw string) string {
	clean := strings.Join(strings.Fields(raw), " ")
	if clean == "" {
		return ""
	}
	if canon, ok := categoryAliases[strings.ToLower(clean)]; ok {
		return canon
	}
	return clean
}

// CanonicalAppID strips dashes/underscores and lowercases an app id so
// catalogs spelling the same app as uptime-kuma, uptime_kuma, or calibre-web /
// calibreweb merge into a single store card while keeping each source's own id.
func CanonicalAppID(id string) string {
	var b strings.Builder
	b.Grow(len(id))
	for _, r := range strings.ToLower(strings.TrimSpace(id)) {
		if r == '-' || r == '_' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// NormalizeSourceURL trims whitespace, trailing slashes, and a trailing
// /catalog.json path segment so pasting a direct catalog.json link resolves to
// its base directory.
func NormalizeSourceURL(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return s
	}
	p := strings.TrimRight(u.Path, "/")
	if strings.HasSuffix(strings.ToLower(p), "/catalog.json") {
		u.Path = strings.TrimRight(p[:len(p)-len("/catalog.json")], "/")
		u.RawPath = ""
		return strings.TrimRight(u.String(), "/")
	}
	return s
}

// ValidSourceURL checks that raw is a valid catalog URL: https:// is required
// unless the host is localhost, loopback, or a private/link-local IP address.
func ValidSourceURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("catalog URL must be https://... (or http:// for a local address)")
	}
	if u.Scheme == "https" {
		return nil
	}
	h := strings.ToLower(u.Hostname())
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".lan") {
		return nil
	}
	if ip := net.ParseIP(h); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		return nil
	}
	return errors.New("catalog URL must use https:// (plain http:// is only allowed for localhost or private network addresses)")
}

// Sources returns the configured sources (not including the local seed).
func (c *Cache) Sources() []Source {
	c.srcMu.RLock()
	defer c.srcMu.RUnlock()
	return append([]Source(nil), c.sources...)
}

// SetSources swaps the configured sources at runtime (the Settings page).
func (c *Cache) SetSources(s []Source) {
	c.srcMu.Lock()
	c.sources = append([]Source(nil), s...)
	c.srcMu.Unlock()
}

func (c *Cache) source(id string) (Source, bool) {
	for _, s := range c.Sources() {
		if s.ID == id {
			return s, true
		}
	}
	return Source{}, false
}

// LocalSeed reports whether a hand-seeded catalog exists at the cache root.
func (c *Cache) LocalSeed() bool {
	_, err := os.Stat(filepath.Join(c.dir, "catalog.json"))
	return err == nil
}

// Available reports whether any catalog (fetched or seeded) is cached.
func (c *Cache) Available() bool {
	if c.LocalSeed() {
		return true
	}
	for _, s := range c.Sources() {
		if _, err := os.Stat(filepath.Join(c.dir, s.ID, "catalog.json")); err == nil {
			return true
		}
	}
	return false
}

// Unfetched returns sources that have no cached catalog yet (fresh adds) --
// the ones worth auto-fetching at startup.
func (c *Cache) Unfetched() []Source {
	var out []Source
	for _, s := range c.Sources() {
		if _, err := os.Stat(filepath.Join(c.dir, s.ID, "catalog.json")); err != nil {
			out = append(out, s)
		}
	}
	return out
}

// RefreshAll re-fetches every configured source; per-source failures are
// joined so one dead catalog doesn't hide the others' success.
func (c *Cache) RefreshAll(ctx context.Context) error {
	var errs []error
	for _, s := range c.Sources() {
		if err := c.RefreshOne(ctx, s.ID); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.Name, err))
		}
	}
	return errors.Join(errs...)
}

type fetchedIcon struct {
	rel  string
	data []byte
}

type fetchedCatalog struct {
	raw   []byte
	icons []fetchedIcon
}

// fetchSource downloads and parses a source's catalog.json and icons in memory
// with no cache lock held, so slow remote fetches never stall store or plan reads.
func (c *Cache) fetchSource(ctx context.Context, src Source) (*fetchedCatalog, error) {
	raw, err := c.fetch(ctx, src, "catalog.json")
	if err != nil {
		return nil, fmt.Errorf("fetch catalog.json: %w", err)
	}
	var doc struct {
		Icon  string            `json:"icon"` // catalog-level branding icon
		Apps  []map[string]any  `json:"apps"`
		Bases []json.RawMessage `json:"bases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse catalog.json: %w", err)
	}
	if doc.Apps == nil && doc.Bases == nil {
		return nil, errors.New("parse catalog.json: missing apps list (or bases list)")
	}

	type iconJob struct {
		appID string // "" = catalog branding icon
		icon  string
	}
	var jobs []iconJob
	if doc.Icon != "" {
		jobs = append(jobs, iconJob{icon: doc.Icon})
	}
	for _, a := range doc.Apps {
		appID, _ := a["id"].(string)
		icon, _ := a["icon"].(string)
		if appID != "" && icon != "" {
			jobs = append(jobs, iconJob{appID: appID, icon: icon})
		}
	}

	results := make([]fetchedIcon, len(jobs))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, j iconJob) {
			defer wg.Done()
			defer func() { <-sem }()
			data, ext, ok := c.pullIcon(ctx, src, j.icon)
			if !ok {
				return
			}
			rel := "icon" + ext
			if j.appID != "" {
				rel = filepath.Join("icons", safeID(j.appID)+ext)
			}
			results[idx] = fetchedIcon{rel: rel, data: data}
		}(i, job)
	}
	wg.Wait()

	icons := make([]fetchedIcon, 0, len(jobs))
	for _, ic := range results {
		if ic.rel != "" {
			icons = append(icons, ic)
		}
	}
	return &fetchedCatalog{raw: raw, icons: icons}, nil
}

// writeSource commits a fetched catalog and its icons under c.dir/<srcID>/.
// Caller holds c.mu.Lock().
func (c *Cache) writeSource(srcID string, fc *fetchedCatalog) error {
	baseDir := filepath.Join(c.dir, safeID(srcID))
	if err := os.MkdirAll(filepath.Join(baseDir, "icons"), 0o755); err != nil {
		return err
	}
	for _, ic := range fc.icons {
		writeAtomic(filepath.Join(baseDir, ic.rel), ic.data)
	}
	// Manifests are fetched lazily at install and cached; a refresh must drop
	// them or the wizard keeps serving the manifest from the first install.
	os.RemoveAll(filepath.Join(baseDir, "manifests"))
	// The published document is stored verbatim: unknown fields survive, and
	// all path rewriting happens at merge time.
	return writeAtomic(filepath.Join(baseDir, "catalog.json"), fc.raw)
}

// RefreshOne re-fetches a single source's catalog.json + icons and clears its
// cached manifests, which are re-fetched lazily on the next install.
func (c *Cache) RefreshOne(ctx context.Context, id string) error {
	src, ok := c.source(id)
	if !ok {
		return fmt.Errorf("no such catalog %q", id)
	}
	fc, err := c.fetchSource(ctx, src)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Re-check under the lock so a source deleted mid-refresh never writes
	// stale files back to disk.
	cur, ok := c.source(id)
	if !ok || NormalizeSourceURL(cur.URL) != NormalizeSourceURL(src.URL) {
		return nil
	}
	return c.writeSource(src.ID, fc)
}

// StageSource validates and caches a newly submitted source before it is added
// to settings, leaving disk and configured sources untouched if fetching fails.
func (c *Cache) StageSource(ctx context.Context, src Source) error {
	fc, err := c.fetchSource(ctx, src)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.source(src.ID); exists {
		return fmt.Errorf("a catalog with that name already exists")
	}
	return c.writeSource(src.ID, fc)
}

// Merged builds the store document served at /catalog/catalog.json: one entry
// per app id, with a "sources" array of every catalog that offers it (each
// carrying that catalog's own manifest_url, icon, image, version and
// variants). Catalogs are visited in PRIORITY order -- configured order (top =
// highest), local seed last as a fallback -- and within a group:
//
//   - sources[] is priority-ordered, so the install wizard lists repositories
//     high-to-low and defaults to sources[0];
//   - the default install fields (manifest_url, version, variants, the badge)
//     come from the highest-priority source;
//   - sparse display fields (icon, description, links) COALESCE down the
//     priority list -- the highest-priority source that actually has one wins,
//     so a terse top catalog still borrows a lower one's icon.
func (c *Cache) Merged() ([]byte, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var order []string // first-seen app ids, for stable output
	grouped := map[string]map[string]any{}

	add := func(id, name, dir string) {
		raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
		if err != nil {
			return
		}
		var doc struct {
			OS   []string         `json:"os"`
			Apps []map[string]any `json:"apps"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			return
		}
		for _, a := range doc.Apps {
			appID, _ := a["id"].(string)
			if appID == "" {
				continue
			}
			// Out before grouping: grouped by id, another OS's image could lead
			// the card (daemonless's FreeBSD jellyfin over linuxserver's).
			osList := entryOS(a, doc.OS)
			if c.RunsOn != nil && len(osList) > 0 && !c.RunsOn(osList) {
				continue
			}
			if minVer, _ := a["min_catalog_version"].(string); !CatalogVersionSupported(minVer) {
				continue
			}
			if len(osList) > 0 {
				a["os"] = osList
			}
			icon, _ := a["icon"].(string)
			manifestURL, _ := a["manifest_url"].(string)
			if id != LocalID {
				icon = c.cachedIcon(id, appID)
				manifestURL = "/catalog/" + id + "/manifests/" + safeID(appID) + ".yaml"
			}
			// Local seed keeps its original /catalog/... paths (that's where
			// its files are); configured sources are scoped by id. Sparse
			// display fields ride along so the group can coalesce them.
			if cat, _ := a["category"].(string); cat != "" {
				a["category"] = NormalizeCategory(cat)
			}
			a["upstream_url"] = cleanHTTPURL(a["upstream_url"])
			a["web_url"] = cleanHTTPURL(a["web_url"])
			src := map[string]any{
				"app_id":       appID,
				"catalog":      id,
				"catalog_name": name,
				"catalog_icon": c.CatalogIcon(id),
				"manifest_url": manifestURL,
				"icon":         icon,
				"image":        a["image"],
				"version":      a["version"],
				"variants":     a["variants"],
				"parts":        a["parts"],
				"description":  a["description"],
				"upstream_url": a["upstream_url"],
				"web_url":      a["web_url"],
			}
			if len(osList) > 0 {
				src["os"] = osList
			}
			groupKey := CanonicalAppID(appID)
			if groupKey == "" {
				groupKey = appID
			}
			if existing, ok := grouped[groupKey]; ok {
				sameCatalog := false
				for _, s := range existing["sources"].([]map[string]any) {
					if s["catalog"] == id {
						sameCatalog = true
						break
					}
				}
				if !sameCatalog {
					existing["sources"] = append(existing["sources"].([]map[string]any), src)
					continue
				}
				// Never collapse two distinct ids published by the same catalog.
				groupKey = id + ":" + appID
			}
			// Highest priority to provide this app: its fields lead, and its
			// own source heads the (priority-ordered) list.
			a["catalog"] = id
			a["catalog_name"] = name
			a["catalog_icon"] = c.CatalogIcon(id)
			a["icon"] = icon
			a["manifest_url"] = manifestURL
			a["sources"] = []map[string]any{src}
			grouped[groupKey] = a
			order = append(order, groupKey)
		}
	}

	// Priority order: configured catalogs (as stored, top = highest), then the
	// local seed as the lowest-priority fallback.
	for _, s := range c.Sources() {
		if s.Disabled {
			continue // configured but turned off -- its apps stay out of the store
		}
		add(s.ID, s.Name, filepath.Join(c.dir, s.ID))
	}
	if c.LocalSeed() {
		add(LocalID, "local seed", c.dir)
	}

	// Coalesce sparse display fields down each group's priority-ordered sources.
	for _, id := range order {
		g := grouped[id]
		srcs := g["sources"].([]map[string]any)
		for _, field := range []string{"icon", "description", "upstream_url", "web_url"} {
			if cur, _ := g[field].(string); cur != "" {
				continue // highest-priority already has it
			}
			for _, src := range srcs {
				if v, _ := src[field].(string); v != "" {
					g[field] = v
					break
				}
			}
		}
	}

	apps := make([]map[string]any, 0, len(order))
	for _, id := range order {
		apps = append(apps, grouped[id])
	}
	// Case-insensitive by name, then id: publishers' order is not trusted, and
	// several merged catalogs would otherwise interleave unpredictably.
	sort.SliceStable(apps, func(i, j int) bool {
		a, _ := apps[i]["name"].(string)
		b, _ := apps[j]["name"].(string)
		if la, lb := strings.ToLower(a), strings.ToLower(b); la != lb {
			return la < lb
		}
		ia, _ := apps[i]["id"].(string)
		ib, _ := apps[j]["id"].(string)
		return ia < ib
	})
	return json.Marshal(map[string]any{"apps": apps})
}

// cachedIcon returns the served path of a source app's locally cached icon,
// or "" when the icon fetch failed (UI shows a letter placeholder).
func (c *Cache) cachedIcon(srcID, appID string) string {
	matches, _ := filepath.Glob(filepath.Join(c.dir, srcID, "icons", safeID(appID)+".*"))
	if len(matches) == 0 {
		return ""
	}
	return "/catalog/" + srcID + "/icons/" + filepath.Base(matches[0])
}

// CatalogIcon returns the served path of a source's cached branding icon, or
// "" when it has none. For the local seed that's a root-level icon.<ext>.
func (c *Cache) CatalogIcon(id string) string {
	if id == LocalID {
		matches, _ := filepath.Glob(filepath.Join(c.dir, "icon.*"))
		if len(matches) == 0 {
			return ""
		}
		return "/catalog/" + filepath.Base(matches[0])
	}
	matches, _ := filepath.Glob(filepath.Join(c.dir, safeID(id), "icon.*"))
	if len(matches) == 0 {
		return ""
	}
	return "/catalog/" + safeID(id) + "/" + filepath.Base(matches[0])
}

// FetchedAt is when a source's catalog.json was last written (zero = never).
func (c *Cache) FetchedAt(id string) time.Time {
	dir := c.dir
	if id != LocalID {
		dir = filepath.Join(c.dir, safeID(id))
	}
	fi, err := os.Stat(filepath.Join(dir, "catalog.json"))
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// AppCount reports how many apps a source's cached catalog holds (0 = not
// fetched yet). Works for LocalID too.
func (c *Cache) AppCount(id string) int {
	dir := c.dir
	if id != LocalID {
		dir = filepath.Join(c.dir, safeID(id))
	}
	raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
	if err != nil {
		return 0
	}
	var doc struct {
		Apps []json.RawMessage `json:"apps"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return 0
	}
	return len(doc.Apps)
}

// RemoveSourceFiles deletes a source's cached files (catalog.json, icons,
// manifests). For LocalID that means the root-level seed files only -- never
// the per-source dirs beside them.
func (c *Cache) RemoveSourceFiles(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == LocalID {
		var errs []error
		errs = append(errs, os.Remove(filepath.Join(c.dir, "catalog.json")))
		errs = append(errs, os.RemoveAll(filepath.Join(c.dir, "icons")))
		errs = append(errs, os.RemoveAll(filepath.Join(c.dir, "manifests")))
		for _, err := range errs {
			if err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	}
	return os.RemoveAll(filepath.Join(c.dir, safeID(id)))
}

// ManifestAny resolves a manifest by app id across every source (local seed
// first, then configured catalogs), returning the first hit. It backs the
// legacy source-less /catalog/manifests/<app>.yaml route so a browser holding
// a pre-multi-catalog catalog.json (whose manifest_urls lack the source
// segment) can still install.
func (c *Cache) ManifestAny(ctx context.Context, appID string) ([]byte, error) {
	ids := []string{LocalID}
	for _, s := range c.Sources() {
		ids = append(ids, s.ID)
	}
	var lastErr error
	for _, id := range ids {
		if id == LocalID && !c.LocalSeed() {
			continue
		}
		if b, err := c.Manifest(ctx, id, appID); err == nil {
			return b, nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("manifest %q not found in any catalog", appID)
	}
	return nil, lastErr
}

// Manifest returns a stack manifest for an app of the given source, serving
// the cached copy or lazily fetching + caching it on first use. The local
// seed has no URL to fetch from -- cache-only.
func (c *Cache) Manifest(ctx context.Context, srcID, appID string) ([]byte, error) {
	dir := c.dir
	if srcID != LocalID {
		dir = filepath.Join(c.dir, safeID(srcID))
	}
	p := filepath.Join(dir, "manifests", safeID(appID)+".yaml")
	if b, err := os.ReadFile(p); err == nil {
		return b, nil
	}
	src, ok := c.source(srcID)
	if !ok {
		return nil, fmt.Errorf("no such catalog %q", srcID)
	}
	b, err := c.fetch(ctx, src, "manifests/"+safeID(appID)+".yaml")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err == nil {
		writeAtomic(p, b)
	}
	return b, nil
}

// writeAtomic writes via a temp file + rename so a concurrent reader (Merged,
// the catalog file server) never sees a half-written catalog or icon.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

var iconExtOrder = []string{".svg", ".png", ".webp", ".jpg", ".jpeg"}

// findIconInDir returns the cached icon file for appID inside dir without
// glob metacharacter traps, skipping directories and non-image files.
func findIconInDir(dir, appID string) string {
	safeApp := safeID(appID)
	if safeApp == "" || safeApp == "." || safeApp == ".." {
		return ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	found := map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(path.Ext(name))
		stem := strings.TrimSuffix(name, path.Ext(name))
		if stem != safeApp {
			continue
		}
		full := filepath.Join(dir, name)
		if fileExists(full) {
			found[ext] = full
		}
	}
	for _, ext := range iconExtOrder {
		if p, ok := found[ext]; ok {
			return p
		}
	}
	return ""
}

// AppIconPath returns the on-disk path of an app's cached icon from the first
// source that has it, or "" -- for copying into a stack at install.
func (c *Cache) AppIconPath(appID string) string {
	if c == nil || appID == "" {
		return ""
	}
	for _, s := range c.Sources() {
		if p := findIconInDir(filepath.Join(c.dir, safeID(s.ID), "icons"), appID); p != "" {
			return p
		}
	}
	if c.LocalSeed() {
		return findIconInDir(filepath.Join(c.dir, "icons"), appID)
	}
	return ""
}

func (c *Cache) hasSource(id string) bool {
	if id == LocalID {
		return c.LocalSeed()
	}
	if _, ok := c.source(id); ok {
		return true
	}
	_, err := os.Stat(filepath.Join(c.dir, safeID(id), "catalog.json"))
	return err == nil
}

// AppIconPathFor returns the cached icon path for appID scoped to catalogID
// when that origin catalog still exists, preventing cross-catalog collisions
// when two catalogs share an app id. Falls back across all sources only when
// catalogID is empty or the origin catalog is gone.
func (c *Cache) AppIconPathFor(catalogID, appID string) string {
	if c == nil || appID == "" {
		return ""
	}
	catalogID = strings.TrimSpace(catalogID)
	if catalogID == LocalID {
		if p := findIconInDir(filepath.Join(c.dir, "icons"), appID); p != "" {
			return p
		}
		if c.LocalSeed() {
			return ""
		}
	} else if catalogID != "" {
		safeCat := safeID(catalogID)
		if safeCat != "" && safeCat != "." && safeCat != ".." {
			if p := findIconInDir(filepath.Join(c.dir, safeCat, "icons"), appID); p != "" {
				return p
			}
			if c.hasSource(catalogID) {
				return ""
			}
		}
	}
	return c.AppIconPath(appID)
}

// ResolveLocalIconPath resolves a /catalog/... icon URL to an on-disk file
// strictly inside the local cache directory without making network requests.
func (c *Cache) ResolveLocalIconPath(rawURL string) string {
	if c == nil {
		return ""
	}
	trimmed := strings.TrimSpace(rawURL)
	trimmed = strings.TrimPrefix(trimmed, ".")
	if !strings.HasPrefix(trimmed, "/catalog/") {
		return ""
	}
	if strings.ContainsAny(trimmed, `\?#`) {
		return ""
	}
	rel := strings.TrimPrefix(trimmed, "/catalog/")
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." || seg == "." {
			return ""
		}
	}
	parts := strings.Split(rel, "/")
	var candidate string
	switch {
	case len(parts) == 2 && parts[0] == "icons":
		file := safeID(parts[1])
		if file == "" || file == "." || file == ".." {
			return ""
		}
		candidate = c.LegacyIconPath(file)
	case len(parts) == 3 && parts[1] == "icons":
		src := safeID(parts[0])
		file := safeID(parts[2])
		if src == "" || src == "." || src == ".." || file == "" || file == "." || file == ".." {
			return ""
		}
		candidate = filepath.Join(c.dir, src, "icons", file)
	default:
		return ""
	}
	if candidate == "" || !fileExists(candidate) {
		return ""
	}
	realBase, err := filepath.EvalSymlinks(c.dir)
	if err != nil {
		return ""
	}
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return ""
	}
	if !strings.HasPrefix(realTarget, realBase+string(filepath.Separator)) || !fileExists(realTarget) {
		return ""
	}
	return realTarget
}

// FilePath returns the on-disk path for a cached file (merged-doc siblings:
// icons/..., <src>/icons/..., legacy root files).
func (c *Cache) FilePath(rel string) string {
	return filepath.Join(c.dir, filepath.Clean("/"+rel))
}

// LegacyIconPath resolves an old-style source-less "icons/<file>" request
// across the local seed and every configured source, returning the on-disk
// path of the first match (or "" if none). Backs stale browsers holding a
// pre-multi-catalog catalog.json whose icon paths lack a source segment.
func (c *Cache) LegacyIconPath(file string) string {
	file = safeID(file)
	if p := filepath.Join(c.dir, "icons", file); fileExists(p) {
		return p // local seed
	}
	for _, s := range c.Sources() {
		if p := filepath.Join(c.dir, s.ID, "icons", file); fileExists(p) {
			return p
		}
	}
	return ""
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// pullIcon fetches an app's icon from wherever the catalog points -- an
// absolute URL on the same host as the source, or a /catalog/icons/... path
// relative to the source.
func (c *Cache) pullIcon(ctx context.Context, src Source, icon string) (data []byte, ext string, ok bool) {
	if strings.HasPrefix(icon, "http") {
		if !sameHost(icon, src.URL) {
			return nil, "", false
		}
		b, err := c.get(ctx, icon)
		return b, ".svg", err == nil
	}
	b, err := c.fetch(ctx, src, strings.TrimPrefix(icon, "/catalog/"))
	return b, path.Ext(icon), err == nil
}

func sameHost(rawA, rawB string) bool {
	ua, errA := url.Parse(rawA)
	ub, errB := url.Parse(rawB)
	if errA != nil || errB != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Host, ub.Host)
}

func cleanHTTPURL(v any) string {
	s, _ := v.(string)
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return s
}

func (c *Cache) fetch(ctx context.Context, src Source, rel string) ([]byte, error) {
	base := strings.TrimRight(src.URL, "/")
	if base == "" {
		return nil, fmt.Errorf("catalog %q has no source URL", src.ID)
	}
	return c.get(ctx, base+"/"+rel)
}

func (c *Cache) get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// safeID strips any path components from an id used to build a file path.
func safeID(id string) string {
	return path.Base(filepath.Clean("/" + id))
}

// AppImage is the image repo an app's catalog entry names (the app's own
// image, without a tag), from the first enabled source that has the app; ""
// when none does.
func (c *Cache) AppImage(appID string) string {
	return c.AppImageFor("", appID)
}

// AppImageFor returns the image repo an app's catalog entry names (without a
// tag), scoped to catalogID when that origin catalog still exists so
// multi-catalog apps sharing an appID never cross-contaminate tags. Falls back
// across enabled sources (and local seed) only when catalogID is empty or the
// origin catalog is gone.
func (c *Cache) AppImageFor(catalogID, appID string) string {
	if c == nil || appID == "" {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	scan := func(dir string) string {
		raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
		if err != nil {
			return ""
		}
		var doc struct {
			Apps []struct {
				ID    string `json:"id"`
				Image string `json:"image"`
			} `json:"apps"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			return ""
		}
		for _, a := range doc.Apps {
			if a.ID == appID {
				return strings.TrimSpace(a.Image)
			}
		}
		return ""
	}
	catalogID = strings.TrimSpace(catalogID)
	if catalogID == LocalID {
		if img := scan(c.dir); img != "" {
			return img
		}
		if c.LocalSeed() {
			return ""
		}
	} else if catalogID != "" {
		safeCat := safeID(catalogID)
		if safeCat != "" && safeCat != "." && safeCat != ".." {
			if img := scan(filepath.Join(c.dir, safeCat)); img != "" {
				return img
			}
			if c.hasSource(catalogID) {
				return ""
			}
		}
	}
	for _, s := range c.Sources() {
		if s.Disabled {
			continue
		}
		if img := scan(filepath.Join(c.dir, safeID(s.ID))); img != "" {
			return img
		}
	}
	if c.LocalSeed() {
		return scan(c.dir)
	}
	return ""
}

// TagScheme returns the tag scheme an image repo's catalog entry declares:
// every rolling channel tag it publishes (each variant's id, plus that
// variant's aliases), and a mapping from each alias to the channel it follows.
// Both are empty when no catalog entry claims the repo -- an adopted stack on
// a third-party image -- and the caller falls back to inferring the scheme.
//
// The lookup is by image repo, not app id, because a stack's images need not
// all belong to the app that installed it: a sparkyfitness compose pulls
// ghcr.io/daemonless/postgres, whose scheme lives on the postgres entry.
func (c *Cache) TagScheme(repo string) (channels []string, aliases map[string]string) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return nil, nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()

	scan := func(dir string) bool {
		raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
		if err != nil {
			return false
		}
		var doc struct {
			Apps []struct {
				Image    string `json:"image"`
				Variants []struct {
					ID      string   `json:"id"`
					Aliases []string `json:"aliases"`
				} `json:"variants"`
			} `json:"apps"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			return false
		}
		for _, a := range doc.Apps {
			if a.Image != repo || len(a.Variants) == 0 {
				continue
			}
			aliases = map[string]string{}
			for _, v := range a.Variants {
				if v.ID == "" {
					continue
				}
				channels = append(channels, v.ID)
				for _, al := range v.Aliases {
					if al == "" || al == v.ID {
						continue
					}
					channels = append(channels, al)
					aliases[al] = v.ID
				}
			}
			return true
		}
		return false
	}

	// Same priority order as Merged, so the entry that supplies the app's
	// install fields is the one that describes its tags.
	for _, s := range c.Sources() {
		if s.Disabled {
			continue
		}
		if scan(filepath.Join(c.dir, s.ID)) {
			return channels, aliases
		}
	}
	if c.LocalSeed() && scan(c.dir) {
		return channels, aliases
	}
	return nil, nil
}

// entryOS is the OS list an entry declares, else its catalog's.
func entryOS(a map[string]any, catalogOS []string) []string {
	if l, ok := a["os"].([]any); ok && len(l) > 0 {
		var out []string
		for _, v := range l {
			if s, ok := v.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return catalogOS
}

// Variant is one build channel declared on a catalog entry.
type Variant struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Default bool     `json:"default,omitempty"`
	Image   string   `json:"image,omitempty"`
	Version string   `json:"version,omitempty"`
	Aliases []string `json:"aliases,omitempty"`
}

// Entry is the catalog metadata an install plan needs for an app.
type Entry struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	Class             string    `json:"class"`
	Image             string    `json:"image"`
	Version           string    `json:"version"`
	MinCatalogVersion string    `json:"min_catalog_version,omitempty"`
	Variants          []Variant `json:"variants"`
	OS                []string  `json:"os"`
}

// AppEntry resolves an app's catalog entry and manifest from srcID, or from the
// highest-priority enabled source that offers it for this OS when srcID is "".
// Entries declaring a min_catalog_version newer than SupportedCatalogVersion
// are rejected so incompatible future manifests cannot be installed.
func (c *Cache) AppEntry(ctx context.Context, srcID, appID string) (Entry, []byte, error) {
	findEntry := func(id string) (entry Entry, found bool, unsupportedErr error) {
		c.mu.RLock()
		defer c.mu.RUnlock()
		dir := c.dir
		if id != LocalID {
			dir = filepath.Join(c.dir, safeID(id))
		}
		raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
		if err != nil {
			return Entry{}, false, nil
		}
		var doc struct {
			OS   []string `json:"os"`
			Apps []Entry  `json:"apps"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			return Entry{}, false, nil
		}
		for _, a := range doc.Apps {
			if a.ID != appID {
				continue
			}
			osList := a.OS
			if len(osList) == 0 {
				osList = doc.OS
			}
			if srcID == "" && c.RunsOn != nil && len(osList) > 0 && !c.RunsOn(osList) {
				continue
			}
			if !CatalogVersionSupported(a.MinCatalogVersion) {
				return Entry{}, false, fmt.Errorf("%w: %s requires catalog version %s (this fjord supports up to %s)",
					ErrUnsupportedCatalogVersion, appID, strings.TrimSpace(a.MinCatalogVersion), SupportedCatalogVersion)
			}
			a.OS = osList
			a.Image = strings.TrimSpace(a.Image)
			return a, true, nil
		}
		return Entry{}, false, nil
	}

	if srcID != "" {
		e, _, unsupportedErr := findEntry(srcID)
		if unsupportedErr != nil {
			return Entry{}, nil, unsupportedErr
		}
		if e.ID == "" {
			e.ID = appID
		}
		b, err := c.Manifest(ctx, srcID, appID)
		return e, b, err
	}

	var sources []string
	for _, s := range c.Sources() {
		if !s.Disabled {
			sources = append(sources, s.ID)
		}
	}
	if c.LocalSeed() {
		sources = append(sources, LocalID)
	}
	var lastErr error
	var unsupportedErr error
	unsupportedSources := map[string]bool{}
	for _, id := range sources {
		e, ok, uerr := findEntry(id)
		if uerr != nil {
			unsupportedSources[id] = true
			if unsupportedErr == nil {
				unsupportedErr = uerr
			}
			continue
		}
		if ok {
			b, err := c.Manifest(ctx, id, appID)
			if err == nil {
				return e, b, nil
			}
			lastErr = err
		}
	}
	for _, id := range sources {
		if unsupportedSources[id] {
			continue
		}
		if b, err := c.Manifest(ctx, id, appID); err == nil {
			return Entry{ID: appID}, b, nil
		} else {
			lastErr = err
		}
	}
	if unsupportedErr != nil {
		return Entry{}, nil, unsupportedErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("manifest %q not found in any catalog", appID)
	}
	return Entry{}, nil, lastErr
}
