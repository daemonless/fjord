package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/engine"
)

var (
	hasZFSStorageFn         = dataset.HasZFS
	planLocationDatasetFn   = dataset.PlanLocation
	createLocationDatasetFn = dataset.CreateLocation
	planLocationInPoolFn    = dataset.PlanLocationInPool
	createLocationInPoolFn  = dataset.CreateLocationInPool
	listStoragePoolsFn      = dataset.ListPools
	storageJailedFn         = engine.Jailed
)

func planLocationInPool(ctx context.Context, dir, pool string) dataset.LocationPlan {
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return planLocationDatasetFn(ctx, dir)
	}
	return planLocationInPoolFn(ctx, dir, pool)
}

func createLocationInPool(ctx context.Context, dir, pool string) (string, error) {
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return createLocationDatasetFn(ctx, dir)
	}
	return createLocationInPoolFn(ctx, dir, pool)
}

const defaultZFSSuggestedPath = "/containers"

func dirHasEntries(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

func (s *server) defaultAppDataUnused() bool {
	def := filepath.Clean(filepath.Join(s.fjordRoot, "containers"))
	if dirHasEntries(def) {
		return false
	}
	if s.manager == nil {
		return true
	}
	stacks, err := s.manager.List()
	if err != nil {
		return true
	}
	for _, st := range stacks {
		full, gerr := s.manager.Get(st.Name)
		if gerr != nil {
			continue
		}
		if bindsInside(stackMounts(full), def) {
			return false
		}
	}
	return true
}

func (s *server) suggestedZFSLocation(ctx context.Context) (loc, ds string, already bool) {
	if s.unsafeDataLocation(defaultZFSSuggestedPath) != "" {
		return "", "", false
	}
	plan := planLocationDatasetFn(ctx, defaultZFSSuggestedPath)
	if plan.AlreadyDataset {
		return plan.Path, plan.Dataset, true
	}
	if plan.Creatable {
		return plan.Path, plan.Dataset, false
	}
	return "", "", false
}

// handleStorageSettings reads (GET) or sets (POST) the App data locations --
// the ordered list of "<base>/<slug>/<name>" roots for app config/data. The
// first is the default; with more than one, the install wizard offers a pick.
// Only affects NEW installs; existing stacks keep their recorded paths.
func (s *server) handleStorageSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		ctx = dataset.WithInventory(ctx)

		st := loadSettings(s.fjordRoot)
		configured := len(st.AppData) > 0 || os.Getenv("FJORD_STORAGE_BASE") != ""
		defPath := filepath.Join(s.fjordRoot, "containers")
		locs := s.appDataLocations()

		hasZFS := hasZFSStorageFn(ctx)
		canCreate := hasZFS && !storageJailedFn()
		resp := map[string]any{
			"locations":        locs,
			"base":             locs[0],
			"default":          defPath,
			"configured":       configured,
			"defaultHasData":   !s.defaultAppDataUnused(),
			"hasZfs":           hasZFS,
			"canCreateDataset": canCreate,
		}
		if hasZFS {
			if pools := listStoragePoolsFn(ctx); len(pools) > 0 {
				resp["pools"] = pools
			}
		}
		if canCreate {
			if sugLoc, sugDS, exists := s.suggestedZFSLocation(ctx); sugLoc != "" {
				resp["suggestedLocation"] = sugLoc
				resp["suggestedDataset"] = sugDS
				resp["suggestedExists"] = exists
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)

	case http.MethodPost:
		var req struct {
			Locations     []string `json:"locations"`
			Base          string   `json:"base"`          // legacy single-folder form
			CreateDataset bool     `json:"createDataset"` // ensure primary location is a ZFS dataset
			Pool          string   `json:"pool"`          // optional ZFS pool for top-level location
		}
		if err := decodeNonNullJSON(r.Body, &req); err != nil {
			http.Error(w, "invalid JSON payload", http.StatusBadRequest)
			return
		}
		if len(req.Locations) == 0 && strings.TrimSpace(req.Base) != "" {
			req.Locations = []string{req.Base}
		}
		// Normalize: trim, drop blanks + duplicates, require absolute paths.
		// An empty list resets to the built-in default.
		seen := map[string]bool{}
		clean := make([]string, 0, len(req.Locations))
		for _, l := range req.Locations {
			if l = strings.TrimSpace(l); l != "/" {
				l = strings.TrimRight(l, "/")
			}
			if l == "" || seen[l] {
				continue
			}
			if !filepath.IsAbs(l) {
				http.Error(w, "App data locations must be absolute paths: "+l, http.StatusBadRequest)
				return
			}
			l = filepath.Clean(l)
			if why := s.unsafeDataLocation(l); why != "" {
				http.Error(w, "not an App data location: "+why+". Pick a folder of its own, like /containers", http.StatusBadRequest)
				return
			}
			seen[l] = true
			clean = append(clean, l)
		}

		existingLocs := map[string]bool{}
		for _, cur := range s.appDataLocations() {
			existingLocs[filepath.Clean(cur)] = true
		}
		addsPath := false
		for _, l := range clean {
			if !existingLocs[l] {
				addsPath = true
				break
			}
		}
		if (addsPath || req.CreateDataset) && !s.requireStepUp(w, r) {
			return
		}

		createdDataset := ""
		if req.CreateDataset && len(clean) > 0 {
			if storageJailedFn() {
				http.Error(w, "cannot create a ZFS dataset from inside a container or jail", http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			ds, err := createLocationInPool(ctx, clean[0], req.Pool)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			createdDataset = ds
		}

		if err := updateSettings(s.fjordRoot, func(st *savedSettings) { st.AppData = clean }); err != nil {
			http.Error(w, "persist: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.triggerConditions()
		out := map[string]any{"locations": s.appDataLocations()}
		if createdDataset != "" {
			out["dataset"] = createdDataset
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
