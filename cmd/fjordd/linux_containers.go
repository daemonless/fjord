package main

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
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
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.linuxContainersPayload(r.Context()))

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
