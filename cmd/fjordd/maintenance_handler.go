package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"sync"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
)

type maintenanceState struct {
	mu          sync.Mutex
	pruning     bool
	pruneEngine string
	deleting    map[string]bool
}

func (s *server) beginPrune(engineName string) bool {
	s.maint.mu.Lock()
	defer s.maint.mu.Unlock()
	if s.maint.pruning {
		return false
	}
	s.maint.pruning = true
	s.maint.pruneEngine = engineName
	return true
}

func (s *server) endPrune() {
	s.maint.mu.Lock()
	s.maint.pruning = false
	s.maint.pruneEngine = ""
	s.maint.mu.Unlock()
}

func (s *server) beginLeftoverDelete(path string) bool {
	s.maint.mu.Lock()
	defer s.maint.mu.Unlock()
	if s.maint.deleting == nil {
		s.maint.deleting = make(map[string]bool)
	}
	if s.maint.deleting[path] {
		return false
	}
	s.maint.deleting[path] = true
	return true
}

func (s *server) endLeftoverDelete(path string) {
	s.maint.mu.Lock()
	delete(s.maint.deleting, path)
	s.maint.mu.Unlock()
}

func (s *server) maintenanceStatus() (bool, string, []string) {
	s.maint.mu.Lock()
	defer s.maint.mu.Unlock()
	deleting := make([]string, 0, len(s.maint.deleting))
	for p := range s.maint.deleting {
		deleting = append(deleting, p)
	}
	sort.Strings(deleting)
	return s.maint.pruning, s.maint.pruneEngine, deleting
}

// handleMaintenanceStatus reports whether storage cleanup or any leftover
// data deletion is currently running so newly opened tabs reflect live work.
func (s *server) handleMaintenanceStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pruning, pruneEngine, deleting := s.maintenanceStatus()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"pruning":     pruning,
		"pruneEngine": pruneEngine,
		"deleting":    deleting,
	})
}

// maintenanceBackend picks the engine named by the request (query or body),
// falling back to the default. Returns the resolved name for the response.
func (s *server) maintenanceBackend(name string) (engine.Backend, string) {
	if name != "" {
		if b, ok := s.backend(name); ok {
			return b, name
		}
	}
	return s.primaryBackend(), s.defaultEngine()
}

type diskUsageCacheInvalidator interface {
	InvalidateDiskUsage()
}

func (s *server) invalidateDiskUsage(be engine.Backend) {
	if inv, ok := be.(diskUsageCacheInvalidator); ok {
		inv.InvalidateDiskUsage()
	}
}

type unusedNetworksReporter interface {
	UnusedNetworksRow(ctx context.Context, keepNetworks, keepProjects []string) (engine.DiskRow, error)
}

func (s *server) keptNetworks() (keepNetworks, keepProjects []string) {
	if s == nil || s.manager == nil {
		return nil, nil
	}
	stacks, err := s.manager.List()
	if err != nil {
		return nil, nil
	}
	seenNet := map[string]bool{}
	for _, st := range stacks {
		keepProjects = append(keepProjects, st.Name)
		if def := st.Name + "_default"; !seenNet[def] {
			seenNet[def] = true
			keepNetworks = append(keepNetworks, def)
		}
		full, gerr := s.manager.Get(st.Name)
		if gerr != nil || full.Compose == "" {
			continue
		}
		for _, att := range composepkg.AttachedNetworks(full.Compose) {
			if att.Network != "" && !seenNet[att.Network] {
				seenNet[att.Network] = true
				keepNetworks = append(keepNetworks, att.Network)
			}
		}
	}
	return keepNetworks, keepProjects
}

// handleDiskUsage reports reclaimable space and prune capabilities for one
// engine (GET ?engine=<name>&refresh=1, default engine when omitted).
func (s *server) handleDiskUsage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	q := r.URL.Query()
	b, name := s.maintenanceBackend(q.Get("engine"))
	if q.Get("refresh") == "1" {
		if inv, ok := b.(diskUsageCacheInvalidator); ok {
			inv.InvalidateDiskUsage()
		}
	}
	rows, err := b.DiskUsage(ctx)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if rows == nil {
		rows = []engine.DiskRow{}
	}
	if nr, ok := b.(unusedNetworksReporter); ok {
		keepNets, keepProjs := s.keptNetworks()
		if netRow, nerr := nr.UnusedNetworksRow(ctx, keepNets, keepProjs); nerr == nil {
			rows = append(rows, netRow)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"engine": name, "capabilities": b.PruneCapabilities(), "rows": rows})
}

// handlePrune reclaims space per the posted options (POST). Prune can take a
// while (removing 100s of images), so it gets a generous timeout.
func (s *server) handlePrune(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Engine string `json:"engine"`
		engine.PruneOptions
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", 400)
		return
	}
	b, name := s.maintenanceBackend(req.Engine)
	if !s.beginPrune(name) {
		http.Error(w, "cleanup is already running", http.StatusConflict)
		return
	}
	defer s.endPrune()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	if req.Networks {
		req.KeepNetworks, req.KeepProjects = s.keptNetworks()
	}
	report, err := b.Prune(ctx, req.PruneOptions)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(report)
}
