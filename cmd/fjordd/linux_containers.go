package main

import (
	"cmp"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/registry"
	"github.com/daemonless/fjord/pkg/stack"
)

// ensureLinuxBasesCatalog adds the Linux Bases catalog once when Linux
// containers are enabled on a non-Linux host. Removing or disabling it later in
// Settings -> Catalogs is remembered via CatalogDefaults so it does not come back.
// Air-gapped or custom-directory deployments (FJORD_CATALOG_URL set, or
// FJORD_CATALOG_DIRECTORY=none/off/custom) never inject catalog.daemonless.io;
// a custom directory instead seeds any linuxCompat bases catalog it advertises.
func (s *server) ensureLinuxBasesCatalog() {
	if s.cat == nil || s.fjordRoot == "" || !s.linuxContainersEnabled() {
		return
	}
	if strings.TrimSpace(os.Getenv("FJORD_CATALOG_URL")) != "" {
		return
	}
	dirURL := s.catalogDir.sourceURL()
	if strings.EqualFold(dirURL, "none") || strings.EqualFold(dirURL, "off") {
		return
	}

	var defaults []catalog.Source
	if s.catalogDir.isDefaultSource() {
		defaults = []catalog.Source{linuxBasesCatalog}
	} else {
		dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		entries := s.catalogDir.list(dctx, "linux")
		cancel()
		for _, e := range entries {
			if e.LinuxCompat && strings.EqualFold(e.Kind, "bases") && e.ID != "" && e.URL != "" {
				name := e.Name
				if name == "" {
					name = e.ID
				}
				defaults = append(defaults, catalog.Source{ID: e.ID, Name: name, URL: e.URL})
			}
		}
	}
	if len(defaults) == 0 {
		return
	}

	wantIDs := make(map[string]bool, len(defaults))
	for _, d := range defaults {
		wantIDs[d.ID] = true
	}

	s.catalogCfgMu.Lock()
	st := loadSettings(s.fjordRoot)
	sources := s.cat.Sources()
	added, given := newDefaults(sources, st.CatalogDefaults, st.CatalogBootstrapped, defaults)
	changed := len(added) != len(sources) || !slices.Equal(given, st.CatalogDefaults)
	if changed {
		if err := updateSettings(s.fjordRoot, func(saved *savedSettings) {
			saved.Catalogs = added
			saved.CatalogDefaults = given
			saved.CatalogBootstrapped = true
		}); err != nil {
			log.Printf("catalog: could not persist linux bases source: %v", err)
			s.catalogCfgMu.Unlock()
			return
		}
		s.cat.SetSources(added)
	}
	s.catalogCfgMu.Unlock()

	if changed {
		for _, unf := range s.cat.Unfetched() {
			if !wantIDs[unf.ID] {
				continue
			}
			src := unf
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				if err := s.cat.RefreshOne(ctx, src.ID); err != nil {
					log.Printf("catalog %s: initial fetch from %s: %v", src.Name, src.URL, err)
				}
			}()
		}
	}
}

// setForeignLinuxCatalogsDisabled disables foreign Linux-only catalogs (such as
// bases-linux on FreeBSD) whenever Allow Linux containers is turned off, and
// re-enables bases-linux when Allow Linux containers is turned back on.
func (s *server) setForeignLinuxCatalogsDisabled(disabled bool) {
	if s.cat == nil || s.fjordRoot == "" || s.effectiveOS() == "linux" {
		return
	}
	hostOS := s.effectiveOS()
	s.catalogCfgMu.Lock()
	sources := slices.Clone(s.cat.Sources())
	changed := false
	var reenabled []catalog.Source
	for i := range sources {
		src := &sources[i]
		isLinuxBases := src.ID == linuxBasesCatalog.ID || strings.TrimRight(src.URL, "/") == linuxBasesCatalog.URL
		osList := s.cat.SourceOS(src.ID)
		isForeignLinux := isLinuxBases || (len(osList) > 0 && slices.Contains(osList, "linux") && !slices.Contains(osList, hostOS))
		if disabled {
			if isForeignLinux && !src.Disabled {
				src.Disabled = true
				changed = true
			}
		} else {
			if isLinuxBases && src.Disabled {
				src.Disabled = false
				changed = true
				reenabled = append(reenabled, *src)
			}
		}
	}
	if changed {
		if err := updateSettings(s.fjordRoot, func(saved *savedSettings) {
			saved.Catalogs = sources
		}); err != nil {
			log.Printf("catalog: could not persist linux catalog disabled=%v: %v", disabled, err)
			s.catalogCfgMu.Unlock()
			return
		}
		s.cat.SetSources(sources)
	}
	s.catalogCfgMu.Unlock()

	for _, src := range reenabled {
		if !s.cat.FetchedAt(src.ID).IsZero() {
			continue
		}
		target := src
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if err := s.cat.RefreshOne(ctx, target.ID); err != nil {
				log.Printf("catalog %s: fetch after re-enable: %v", target.Name, err)
			}
		}()
	}
}

type linuxContainersResponse struct {
	Enabled    bool   `json:"enabled"`
	Supported  bool   `json:"supported"`
	Ready      bool   `json:"ready"`
	CanInstall bool   `json:"canInstall,omitempty"`
	Detail     string `json:"detail,omitempty"`
	Fix        string `json:"fix,omitempty"`
}

func (s *server) effectiveOS() string {
	return cmp.Or(s.hostOSOverride, runtime.GOOS)
}

func (s *server) effectiveArch() string {
	return runtime.GOARCH
}

func (s *server) hostPlatform() string {
	return s.effectiveOS() + "/" + s.effectiveArch()
}

// linuxCompatSupported reports whether this host is non-Linux and has at least
// one enabled engine capable of running linux/<arch> containers.
func (s *server) linuxCompatSupported() bool {
	if s.effectiveOS() == "linux" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, be := range s.backends {
		if be != nil && be.Capabilities().LinuxCompat {
			return true
		}
	}
	return false
}

// linuxContainersEnabled reports whether opt-in Linux containers are enabled
// and at least one enabled engine supports them.
func (s *server) linuxContainersEnabled() bool {
	return s.allowLinux.Load() && s.linuxCompatSupported()
}

func (s *server) engineSupportsLinuxCompat(eng string) bool {
	if eng == "" {
		eng = s.defaultEngine()
	}
	be, ok := s.backend(eng)
	return ok && be != nil && be.Capabilities().LinuxCompat
}

// preferredLinuxCompatEngine returns the default engine when it supports Linux
// compatibility, else the first registered engine that does.
func (s *server) preferredLinuxCompatEngine() string {
	def := s.defaultEngine()
	if s.engineSupportsLinuxCompat(def) {
		return def
	}
	for _, d := range engineDescriptors {
		if s.engineSupportsLinuxCompat(d.Name) {
			return d.Name
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for name, be := range s.backends {
		if be != nil && be.Capabilities().LinuxCompat {
			return name
		}
	}
	return ""
}

// allowedPlatforms returns the OCI platforms eng can run on this host.
func (s *server) allowedPlatforms(eng string) []string {
	if eng == "" {
		eng = s.defaultEngine()
	}
	if be, ok := s.backend(eng); ok && be != nil {
		return engine.SupportedPlatformsFor(s.effectiveOS(), s.effectiveArch(), be.Capabilities(), s.linuxContainersEnabled())
	}
	return []string{s.hostPlatform()}
}

// isLinuxCompatPlatforms reports whether an image's platforms require
// Linuxulator on this host (no native host build, but matches allowed linux/<arch>).
func (s *server) isLinuxCompatPlatforms(imagePlatforms, allowed []string) bool {
	if s.effectiveOS() == "linux" || len(imagePlatforms) == 0 {
		return false
	}
	return !registry.RunsOn(imagePlatforms, []string{s.hostPlatform()}) && registry.RunsOn(imagePlatforms, allowed)
}

// catalogRunsOn decides whether a catalog entry for oses is visible in the store.
func (s *server) catalogRunsOn(oses []string) bool {
	if slices.Contains(oses, s.effectiveOS()) {
		return true
	}
	return s.linuxContainersEnabled() && slices.Contains(oses, "linux")
}

func (s *server) isEntryLinuxOnly(entry catalog.Entry) bool {
	return s.effectiveOS() != "linux" && slices.Contains(entry.OS, "linux") && !slices.Contains(entry.OS, s.effectiveOS())
}

func hasLinuxPlatform(composeYAML string, env map[string]string) bool {
	for _, svc := range composepkg.ParseServices(composeYAML, env) {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(svc.Platform)), "linux/") {
			return true
		}
	}
	return false
}

func (s *server) isStackLinuxCompat(st *stack.Stack) bool {
	if s.effectiveOS() == "linux" || st == nil {
		return false
	}
	return hasLinuxPlatform(st.Compose, st.EnvMap())
}

func (s *server) anyStackLinuxCompat() bool {
	if s.effectiveOS() == "linux" || s.manager == nil {
		return false
	}
	stacks, err := s.manager.List()
	if err != nil {
		return false
	}
	for _, st := range stacks {
		if s.isStackLinuxCompat(st) {
			return true
		}
	}
	return false
}

// ensureLinuxPlatforms injects `platform: linux/<arch>` onto services whose
// registry image only provides linux/<arch> (and not the native host platform).
func (s *server) ensureLinuxPlatforms(ctx context.Context, composeYAML string, env map[string]string, eng string) string {
	if s.effectiveOS() == "linux" || !s.linuxContainersEnabled() || !s.engineSupportsLinuxCompat(eng) {
		return composeYAML
	}
	allowed := s.allowedPlatforms(eng)
	linuxPlat := "linux/" + s.effectiveArch()
	need := map[string]string{}
	pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	for _, svc := range composepkg.ParseServices(composeYAML, env) {
		if svc.Platform != "" || svc.Built || svc.Image == "" || strings.Contains(svc.Image, "@") || strings.Contains(svc.Image, "${") {
			continue
		}
		ps, err := s.platformsOf(pctx, registry.Repo(svc.Image), installTag(svc.Image))
		if err != nil {
			continue
		}
		if s.isLinuxCompatPlatforms(ps, allowed) {
			need[svc.Name] = linuxPlat
		}
	}
	if len(need) == 0 {
		return composeYAML
	}
	if updated, err := composepkg.SetServicePlatforms(composeYAML, need); err == nil {
		return updated
	}
	return composeYAML
}

func (s *server) linuxContainersPayload(ctx context.Context) linuxContainersResponse {
	supported := s.linuxCompatSupported()
	resp := linuxContainersResponse{
		Enabled:   s.linuxContainersEnabled(),
		Supported: supported,
	}
	if !supported {
		return resp
	}
	runOne := s.checkOneFn
	if runOne == nil {
		runOne = doctor.RunOne
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	eng := cmp.Or(s.preferredLinuxCompatEngine(), s.defaultEngine())
	res, ok := runOne(cctx, doctor.Config{Engines: []string{eng}, FjordRoot: s.fjordRoot}, "linuxulator")
	if !ok {
		return resp
	}
	if res.Status == doctor.OK {
		resp.Ready = true
		return resp
	}
	resp.CanInstall = res.Installable
	resp.Detail = res.Detail
	resp.Fix = res.Fix
	return resp
}

func (s *server) handleLinuxContainersSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.linuxContainersPayload(r.Context()))

	case http.MethodPut, http.MethodPost:
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := decodeNonNullJSON(r.Body, &req); err != nil {
			http.Error(w, "invalid JSON payload", http.StatusBadRequest)
			return
		}
		if req.Enabled && !s.linuxCompatSupported() {
			http.Error(w, "no enabled engine on this host supports Linux compatibility", http.StatusConflict)
			return
		}
		if err := updateSettings(s.fjordRoot, func(st *savedSettings) {
			st.AllowLinuxContainers = req.Enabled
		}); err != nil {
			http.Error(w, "persist: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.allowLinux.Store(req.Enabled)
		if req.Enabled {
			s.ensureLinuxBasesCatalog()
			s.setForeignLinuxCatalogsDisabled(false)
		} else {
			s.setForeignLinuxCatalogsDisabled(true)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.linuxContainersPayload(r.Context()))

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
