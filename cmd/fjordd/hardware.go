package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
)

// gpuPlan carries both the app's hardware.gpu intent and this host's current
// render-node GPU availability for the install wizard and stack Settings.
type gpuPlan struct {
	Mode      string   `json:"mode"`
	API       []string `json:"api,omitempty"`
	Vendors   []string `json:"vendors,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Hint      string   `json:"hint,omitempty"`
	Services  []string `json:"services,omitempty"`
	Available bool     `json:"available"`
	Hardware  bool     `json:"hardware"`
	Vendor    string   `json:"vendor,omitempty"`
	Mismatch  string   `json:"mismatch,omitempty"`
	Devices   []string `json:"devices,omitempty"`
	GIDs      []int    `json:"gids,omitempty"`
	Enabled   bool     `json:"enabled"`
}

func stackGPUFromManifest(cfg *manifest.GPUConfig) *stack.GPUConfig {
	if cfg == nil {
		return nil
	}
	return &stack.GPUConfig{
		Mode:     cfg.Mode,
		API:      cfg.API,
		Vendors:  cfg.Vendors,
		Reason:   cfg.Reason,
		Hint:     cfg.Hint,
		Env:      cfg.Env,
		Services: cfg.Services,
	}
}

func gpuVendorMatches(cfg *stack.GPUConfig, info doctor.GPUInfo) (bool, string) {
	if cfg == nil || len(cfg.Vendors) == 0 {
		return true, ""
	}
	host := strings.ToLower(strings.TrimSpace(info.Vendor))
	for _, want := range cfg.Vendors {
		if strings.ToLower(strings.TrimSpace(want)) == host && host != "" {
			return true, ""
		}
	}
	wanted := strings.Join(cfg.Vendors, " or ")
	if info.Vendor != "" {
		return false, fmt.Sprintf("Requires %s GPU (found %s GPU); running on CPU.", wanted, info.Vendor)
	}
	return false, fmt.Sprintf("Requires %s GPU; running on CPU.", wanted)
}

func buildGPUPlan(cfg *stack.GPUConfig, enabled bool, info doctor.GPUInfo) *gpuPlan {
	if cfg == nil {
		return nil
	}
	mode := cfg.Mode
	if mode == "" {
		mode = "optional"
	}
	available := info.Available
	mismatch := ""
	if available {
		if ok, reason := gpuVendorMatches(cfg, info); !ok {
			available = false
			mismatch = reason
		}
	}
	return &gpuPlan{
		Mode:      mode,
		API:       cfg.API,
		Vendors:   cfg.Vendors,
		Reason:    cfg.Reason,
		Hint:      cfg.Hint,
		Services:  cfg.Services,
		Available: available,
		Hardware:  info.Hardware,
		Vendor:    info.Vendor,
		Mismatch:  mismatch,
		Devices:   info.Devices,
		GIDs:      info.GIDs,
		Enabled:   enabled,
	}
}

var detectGPUFn = doctor.DetectGPU

func stackGPUView(st *stack.Stack) *gpuPlan {
	if st == nil || st.State == nil || (st.State.GPU == nil && !st.State.GPUEnabled) {
		return nil
	}
	cfg := st.State.GPU
	if cfg == nil {
		cfg = &stack.GPUConfig{Mode: "optional"}
	}
	return buildGPUPlan(cfg, st.State.GPUEnabled, detectGPUFn())
}

// stackGPU handles POST /api/stacks/<name>/gpu {"enabled": bool}.
// Enabling GPU passthrough requires step-up password confirmation when
// configured, logs to System > History, updates compose.yaml (and
// appjail-director.yml for AppJail), and marks affected services pending.
func (s *server) stackGPU(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "stack not found", http.StatusNotFound)
		return
	}
	if st.State == nil {
		st.State = &stack.State{}
	}
	if st.State.PersistentJail {
		http.Error(w, "host GPU toggle is not supported for persistent jails", http.StatusBadRequest)
		return
	}
	cfg := st.State.GPU
	if cfg == nil {
		cfg = &stack.GPUConfig{Mode: "optional"}
	}
	info := detectGPUFn()
	if req.Enabled {
		if !info.Available {
			http.Error(w, "no GPU render node (/dev/dri/renderD*) is available on this host", http.StatusConflict)
			return
		}
		if ok, reason := gpuVendorMatches(cfg, info); !ok {
			http.Error(w, reason, http.StatusConflict)
			return
		}
		if !s.requireStepUp(w, r) {
			return
		}
	} else if cfg.Mode == "required" {
		http.Error(w, "required host GPU cannot be disabled for this app", http.StatusConflict)
		return
	}

	env := st.EnvMap()
	var changed []string
	if strings.TrimSpace(st.Compose) != "" {
		updatedCompose, err := composepkg.SetServiceGPU(st.Compose, cfg.Services, req.Enabled, info.Devices, info.GIDs, cfg.Env)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		changed = composepkg.ChangedServices(st.Compose, env, updatedCompose, env)
		st.Compose = updatedCompose
	}
	if strings.TrimSpace(st.Director) != "" {
		oldDirector := st.Director
		updatedDirector, err := setDirectorGPU(oldDirector, cfg.Services, req.Enabled, info.Devices, info.GIDs, cfg.Env)
		if err != nil {
			http.Error(w, "appjail GPU config: "+err.Error(), http.StatusInternalServerError)
			return
		}
		st.Director = updatedDirector
		changed = changedDirectorServices(oldDirector, st.Env, st.Makejail, st.Director, st.Env, st.Makejail, changed)
	}

	if err := s.manager.Replace(st, nil); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.manager.UpdateState(name, func(cur *stack.State) *stack.State {
		if cur == nil {
			cur = &stack.State{}
		}
		cur.GPUEnabled = req.Enabled
		cur.GPU = cfg
		return cur
	}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(changed) > 0 {
		s.recordPending(name, changed)
	}
	if s.hist != nil {
		action := "gpu_disable"
		summary := "Disabled host GPU passthrough"
		if req.Enabled {
			action = "gpu_enable"
			summary = "Enabled host GPU passthrough"
		}
		_ = s.hist.Append(history.Entry{
			Stack:   name,
			Action:  action,
			Trigger: history.ByYou,
			Result:  history.OK,
			Message: summary,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(buildGPUPlan(cfg, req.Enabled, info))
}
