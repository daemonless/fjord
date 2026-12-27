package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
)

// savedSettings is the UI-editable configuration, persisted as settings.json
// in the fjord root. Saved values override the corresponding FJORD_* env vars
// (env bootstraps, the UI is the operator's live control).
type savedSettings struct {
	CatalogURL      string           `json:"catalogURL,omitempty"` // legacy single-source form, migrated on load
	Catalogs        []catalog.Source `json:"catalogs,omitempty"`
	DefaultEngine   string           `json:"defaultEngine,omitempty"`   // "" = first available engine
	DisabledEngines []string         `json:"disabledEngines,omitempty"` // engines the operator turned off (Plugins tab)
	DisabledPlugins []string         `json:"disabledPlugins,omitempty"` // provider plugins turned off (plugins.go); on by default
	AppData         []string         `json:"appData,omitempty"`         // App data folders, first = default ("" = <fjordRoot>/containers)
	StorageBase     string           `json:"storageBase,omitempty"`     // legacy single App data folder, migrated into AppData on load
	FolderSets      []FolderSet      `json:"folderSets,omitempty"`      // named host-folder sets offered at install
	Libraries       []FolderSet      `json:"libraries,omitempty"`       // legacy name for FolderSets, migrated on load
	WizardDetail    int              `json:"wizardDetail,omitempty"`    // install wizard disclosure: 1 essentials (default), 2 +Options, 3 +Advanced
	RequireStepUp   bool             `json:"requireStepUp,omitempty"`   // opt-in 1-hour password re-check before Shell & elevated host access
	MutedChecks     []string         `json:"mutedChecks,omitempty"`     // System checks whose banner the operator turned off
	// DefaultNetwork is the old single default, read only to migrate it into
	// DefaultNetworkFor and then cleared. Nothing writes it any more.
	DefaultNetwork string `json:"defaultNetwork,omitempty"`
	// DefaultNetworkFor is what new installs start on, per engine, and it is
	// the only form there is.
	//
	// A network can belong to one engine -- appjail cannot attach to podman's
	// private network and vice versa, and a LAN network may be filled in for
	// one of them. A single shared default could not describe that: it named
	// a network the other engine might not be able to use, and the page had
	// to decide per row whether "Default" meant the shared one or this
	// engine's, which is two meanings on one button.
	DefaultNetworkFor map[string]string `json:"defaultNetworkFor,omitempty"`
	// DefaultRestartFor is the restart policy new installs take, per engine
	// (each offers its own; see engine.Capabilities), as compose spells it;
	// none = unless-stopped.
	DefaultRestartFor   map[string]string `json:"defaultRestartFor,omitempty"`
	CatalogRefresh      string            `json:"catalogRefresh,omitempty"`      // automatic catalog refresh: off | 1h | 6h (default) | 24h
	AutoUpdateStart     string            `json:"autoUpdateStart,omitempty"`     // automatic updates' window, HH:MM (default 03:00)
	AutoUpdateEnd       string            `json:"autoUpdateEnd,omitempty"`       // and its end (default 05:00); may cross midnight
	AutoUpdateDefault   bool              `json:"autoUpdateDefault,omitempty"`   // Keep up to date default for new installs (false = off)
	AutoUpdateOffered   bool              `json:"autoUpdateOffered,omitempty"`   // the offer to turn it on for existing stacks was answered
	CheckStoppedUpdates bool              `json:"checkStoppedUpdates,omitempty"` // include intentionally stopped stacks in update badges and Update all (false = skip)
	SetupDone           bool              `json:"setupDone,omitempty"`           // first-run setup wizard finished (or skipped)
	// The default catalog was added once on first run. Never re-added after
	// that, so removing it in Settings sticks across restarts.
	CatalogBootstrapped bool `json:"catalogBootstrapped,omitempty"`
	// CatalogDefaults are the default catalogs this install has been given,
	// by id. A default added in a later version (daemonless on Linux, 0.4.0)
	// is added once, like the first; removing it sticks the same way.
	CatalogDefaults []string `json:"catalogDefaults,omitempty"`
	// Instance is this fjord's own identity: a permanent random id and a
	// name (the host's, until changed). A names provider shows the name
	// ("fjord on netlab") and keys this fjord's names by the id, so a
	// rename or a move changes nothing there.
	Instance *Instance `json:"instance,omitempty"`
	// NamesLink is a names provider linked by hand (Settings, Names): a
	// reverse proxy on another machine. A stack of this fjord that provides
	// names wins over it.
	NamesLink *NamesLink `json:"namesLink,omitempty"`
	// SelfHTTPS stores Fjord's own HTTPS hostname on the paired reverse proxy
	// and whether plain HTTP from non-loopback LAN peers is refused.
	SelfHTTPS *SelfHTTPSSettings `json:"selfHttps,omitempty"`
	// Automatic ZFS restore points (Settings, Restore points): new-app default
	// policy (off | updates | daily), age retention in days (7 | 14 | 30 | 90),
	// and daily schedule time (HH:MM).
	RestorePointDefault       string `json:"restorePointDefault,omitempty"`
	RestorePointRetentionDays *int   `json:"restorePointRetentionDays,omitempty"`
	RestorePointDailyTime     string `json:"restorePointDailyTime,omitempty"`
	// Timezone is an optional IANA timezone override (e.g. "America/New_York").
	// Empty means follow the host timezone, falling back to UTC.
	Timezone string `json:"timezone,omitempty"`
	// AllowLinuxContainers lets Podman on FreeBSD pull and run linux/<arch>
	// images via Linuxulator (off by default on fresh FreeBSD installs).
	AllowLinuxContainers bool `json:"allow_linux_containers,omitempty"`
}

func settingsPath(fjordRoot string) string {
	return filepath.Join(fjordRoot, "settings.json")
}

// loadSettings returns the saved settings, migrating the legacy single
// catalogURL into a one-entry catalog list. Zero values on a fresh install or
// unreadable file -- config falls back to env.
func loadSettings(fjordRoot string) savedSettings {
	var s savedSettings
	b, err := os.ReadFile(settingsPath(fjordRoot))
	if err != nil {
		return s
	}
	if err := json.Unmarshal(b, &s); err != nil {
		log.Printf("settings: ignoring unparseable %s: %v", settingsPath(fjordRoot), err)
		return savedSettings{}
	}
	if s.CatalogURL != "" && len(s.Catalogs) == 0 {
		s.Catalogs = []catalog.Source{{ID: "default", Name: "default", URL: s.CatalogURL}}
	}
	s.CatalogURL = ""
	if s.StorageBase != "" && len(s.AppData) == 0 {
		s.AppData = []string{s.StorageBase}
	}
	s.StorageBase = ""
	if len(s.Libraries) > 0 && len(s.FolderSets) == 0 {
		s.FolderSets = s.Libraries
	}
	s.Libraries = nil
	// The Books preset split into Audiobooks and Ebooks: an untouched Books
	// set (its preset keyword) was always an ebook library -- "BOOK" is what
	// handed audiobook apps the ebook folder -- so it becomes Ebooks. The id
	// stays, so nothing that refers to it changes.
	hasEbooks := false
	for _, fs := range s.FolderSets {
		hasEbooks = hasEbooks || fs.Name == "Ebooks"
	}
	for i, fs := range s.FolderSets {
		if !hasEbooks && fs.Name == "Books" && fs.Match == "BOOK" {
			s.FolderSets[i].Name, s.FolderSets[i].Match = "Ebooks", "EBOOK|BOOK"
		}
	}
	if s.SelfHTTPS != nil && (!s.SelfHTTPS.Enabled || s.SelfHTTPS.Hostname == "") {
		s.SelfHTTPS.RequireHTTPS = false
	}
	return s
}

// settingsMu serializes read-modify-write cycles: two handlers saving
// different fields at once must not lose each other's change.
var settingsMu sync.Mutex

// saveSettings writes settings.json atomically (temp file + rename in the same
// dir) so a crash mid-write can't leave a truncated file that loads as empty
// and then gets re-saved as empty, wiping catalogs, engines and folder sets.
func saveSettings(fjordRoot string, s savedSettings) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	path := settingsPath(fjordRoot)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".settings-*.json")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// updateSettings load-modifies-saves settings.json so one field's write never
// clobbers the others (catalogs vs default engine live in the same file).
// An exclusive flock serializes offline CLI edits against a running daemon.
func updateSettings(fjordRoot string, mutate func(*savedSettings)) error {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	if err := os.MkdirAll(fjordRoot, 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(settingsPath(fjordRoot)+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	s := loadSettings(fjordRoot)
	mutate(&s)
	return saveSettings(fjordRoot, s)
}

// catalogInfo is the wire format of one catalog row in Settings.
type catalogInfo struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Kind      string   `json:"kind,omitempty"`
	OS        []string `json:"os,omitempty"`
	Apps      int      `json:"apps"`
	Bases     int      `json:"bases,omitempty"`
	Enabled   bool     `json:"enabled"`             // false = configured but excluded from the store
	Icon      string   `json:"icon,omitempty"`      // cached branding icon, served under /catalog/
	Builtin   bool     `json:"builtin,omitempty"`   // the local seed: no URL, nothing to refresh
	FetchedAt string   `json:"fetchedAt,omitempty"` // RFC3339, empty = never fetched
}

func catalogKind(explicitKind, id string, apps, bases int) string {
	switch strings.ToLower(strings.TrimSpace(explicitKind)) {
	case "bases":
		return "bases"
	case "apps":
		return "apps"
	}
	if bases > 0 && apps == 0 {
		return "bases"
	}
	if apps == 0 && bases == 0 && (id == freebsdBasesCatalog.ID || id == linuxBasesCatalog.ID) {
		return "bases"
	}
	return "apps"
}

// handleCatalogs is the catalogs collection: GET lists configured sources
// (plus the local seed when present), POST adds one and fetches it.
func (s *server) handleCatalogs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// Listed in priority order: configured catalogs (top = highest), then
		// the local seed as the lowest-priority fallback.
		out := []catalogInfo{}
		for _, src := range s.cat.Sources() {
			apps, bases := s.cat.AppCount(src.ID), s.cat.BaseCount(src.ID)
			out = append(out, catalogInfo{
				ID: src.ID, Name: src.Name, URL: src.URL, Enabled: !src.Disabled,
				Kind: catalogKind(s.cat.SourceKind(src.ID), src.ID, apps, bases), OS: s.cat.SourceOS(src.ID),
				Apps: apps, Bases: bases, Icon: s.cat.CatalogIcon(src.ID),
				FetchedAt: rfc3339OrEmpty(s.cat.FetchedAt(src.ID)),
			})
		}
		if s.cat.LocalSeed() {
			apps, bases := s.cat.AppCount(catalog.LocalID), s.cat.BaseCount(catalog.LocalID)
			out = append(out, catalogInfo{
				ID: catalog.LocalID, Name: "local seed", Builtin: true, Enabled: true,
				Kind: catalogKind(s.cat.SourceKind(catalog.LocalID), catalog.LocalID, apps, bases), OS: s.cat.SourceOS(catalog.LocalID),
				Apps: apps, Bases: bases, Icon: s.cat.CatalogIcon(catalog.LocalID),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)

	case http.MethodPost:
		var req struct{ Name, URL string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON payload", 400)
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		req.URL = catalog.NormalizeSourceURL(req.URL)
		if req.Name == "" {
			http.Error(w, "catalog name required", 400)
			return
		}
		if err := catalog.ValidSourceURL(req.URL); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		id := slugify(req.Name)
		if id == "" || id == catalog.LocalID {
			http.Error(w, "invalid catalog name", 400)
			return
		}
		for _, src := range s.cat.Sources() {
			if src.ID == id {
				http.Error(w, "a catalog with that name already exists", 409)
				return
			}
			if catalog.NormalizeSourceURL(src.URL) == req.URL {
				http.Error(w, "that catalog URL is already configured as "+src.Name, 409)
				return
			}
		}
		newSrc := catalog.Source{ID: id, Name: req.Name, URL: req.URL}
		// Validate and fetch synchronously before saving so a typo or broken URL
		// never persists an unusable source into settings.json.
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		if err := s.cat.StageSource(ctx, newSrc); err != nil {
			http.Error(w, "could not fetch catalog: "+err.Error(), http.StatusBadGateway)
			return
		}
		s.catalogCfgMu.Lock()
		sources := s.cat.Sources()
		for _, src := range sources {
			if src.ID == id || catalog.NormalizeSourceURL(src.URL) == req.URL {
				s.catalogCfgMu.Unlock()
				http.Error(w, "a catalog with that name or URL already exists", 409)
				return
			}
		}
		sources = append(sources, newSrc)
		if err := updateSettings(s.fjordRoot, func(st *savedSettings) { st.Catalogs = sources }); err != nil {
			s.catalogCfgMu.Unlock()
			_ = s.cat.RemoveSourceFiles(id)
			http.Error(w, "persist: "+err.Error(), 500)
			return
		}
		s.cat.SetSources(sources)
		s.catalogCfgMu.Unlock()
		apps, bases := s.cat.AppCount(id), s.cat.BaseCount(id)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(catalogInfo{
			ID: id, Name: req.Name, URL: req.URL, Enabled: true,
			Kind: catalogKind(s.cat.SourceKind(id), id, apps, bases), OS: s.cat.SourceOS(id),
			Apps: apps, Bases: bases, Icon: s.cat.CatalogIcon(id),
			FetchedAt: rfc3339OrEmpty(s.cat.FetchedAt(id)),
		})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleCatalogRoutes handles one catalog: POST /api/catalogs/<id>/refresh
// and DELETE /api/catalogs/<id> (which also removes its cached files; for the
// local seed that's the only thing deletion means).
func (s *server) handleCatalogRoutes(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/catalogs/"), "/")
	id := parts[0]

	switch {
	case parts[0] == "reorder" && r.Method == http.MethodPost:
		// Reorder catalogs = set priority (top = highest). Drives the merged
		// icon coalesce and the install wizard's repository order/default.
		var req struct {
			Order []string `json:"order"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON payload", 400)
			return
		}
		s.catalogCfgMu.Lock()
		bySrc := map[string]catalog.Source{}
		for _, s := range s.cat.Sources() {
			bySrc[s.ID] = s
		}
		var reordered []catalog.Source
		for _, id := range req.Order { // requested order first
			if src, ok := bySrc[id]; ok {
				reordered = append(reordered, src)
				delete(bySrc, id)
			}
		}
		for _, s := range s.cat.Sources() { // any omitted keep their relative order at the end
			if src, ok := bySrc[s.ID]; ok {
				reordered = append(reordered, src)
			}
		}
		if err := updateSettings(s.fjordRoot, func(st *savedSettings) { st.Catalogs = reordered }); err != nil {
			s.catalogCfgMu.Unlock()
			http.Error(w, "persist: "+err.Error(), 500)
			return
		}
		s.cat.SetSources(reordered)
		s.catalogCfgMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"reordered"}`))

	case len(parts) == 2 && parts[1] == "refresh" && r.Method == http.MethodPost:
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		if err := s.cat.RefreshOne(ctx, id); err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(catalogInfo{ID: id, Apps: s.cat.AppCount(id)})

	case len(parts) == 2 && parts[1] == "toggle" && r.Method == http.MethodPost:
		// Enable/disable: keep the catalog configured+cached but include or exclude
		// its apps from the store (Merged skips disabled sources).
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON payload", 400)
			return
		}
		s.catalogCfgMu.Lock()
		sources := s.cat.Sources()
		found := false
		for i := range sources {
			if sources[i].ID == id {
				sources[i].Disabled = !req.Enabled
				found = true
			}
		}
		if !found {
			s.catalogCfgMu.Unlock()
			http.Error(w, "no such catalog", 404)
			return
		}
		if err := updateSettings(s.fjordRoot, func(st *savedSettings) { st.Catalogs = sources }); err != nil {
			s.catalogCfgMu.Unlock()
			http.Error(w, "persist: "+err.Error(), 500)
			return
		}
		s.cat.SetSources(sources)
		s.catalogCfgMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(catalogInfo{ID: id, Enabled: req.Enabled, Apps: s.cat.AppCount(id)})

	case len(parts) == 1 && r.Method == http.MethodPost:
		// Rename: change the display name only; the id (cache dir, app badges)
		// stays stable, so no re-fetch is needed.
		var req struct{ Name string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON payload", 400)
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" {
			http.Error(w, "catalog name required", 400)
			return
		}
		s.catalogCfgMu.Lock()
		sources := s.cat.Sources()
		found := false
		for i := range sources {
			if sources[i].ID == id {
				sources[i].Name = name
				found = true
			}
		}
		if !found {
			s.catalogCfgMu.Unlock()
			http.Error(w, "no such catalog", 404)
			return
		}
		if err := updateSettings(s.fjordRoot, func(st *savedSettings) { st.Catalogs = sources }); err != nil {
			s.catalogCfgMu.Unlock()
			http.Error(w, "persist: "+err.Error(), 500)
			return
		}
		s.cat.SetSources(sources)
		s.catalogCfgMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "renamed", "name": name})

	case len(parts) == 1 && r.Method == http.MethodDelete:
		if id != catalog.LocalID {
			s.catalogCfgMu.Lock()
			var kept []catalog.Source
			found := false
			for _, src := range s.cat.Sources() {
				if src.ID == id {
					found = true
					continue
				}
				kept = append(kept, src)
			}
			if !found {
				s.catalogCfgMu.Unlock()
				http.Error(w, "no such catalog", 404)
				return
			}
			// A deliberate removal must stick: an empty list is never "fresh
			// install" again after this.
			if err := updateSettings(s.fjordRoot, func(st *savedSettings) { st.Catalogs = kept; st.CatalogBootstrapped = true }); err != nil {
				s.catalogCfgMu.Unlock()
				http.Error(w, "persist: "+err.Error(), 500)
				return
			}
			s.cat.SetSources(kept)
			s.catalogCfgMu.Unlock()
		}
		if err := s.cat.RemoveSourceFiles(id); err != nil {
			http.Error(w, "remove cache: "+err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"deleted"}`))

	default:
		http.Error(w, "not found", 404)
	}
}

// slugify reduces a display name to a filesystem/URL-safe id.
func slugify(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
