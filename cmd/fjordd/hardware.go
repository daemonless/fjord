package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
	"gopkg.in/yaml.v3"
)

// gpuPlan carries both the app's hardware.gpu intent and this host's current
// render-node GPU availability for the install wizard and stack Settings.
type gpuPlan struct {
	Mode        string   `json:"mode"`
	API         []string `json:"api,omitempty"`
	Vendors     []string `json:"vendors,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Hint        string   `json:"hint,omitempty"`
	HintPending bool     `json:"hintPending,omitempty"`
	Services    []string `json:"services,omitempty"`
	Available   bool     `json:"available"`
	Hardware    bool     `json:"hardware"`
	Vendor      string   `json:"vendor,omitempty"`
	Mismatch    string   `json:"mismatch,omitempty"`
	Devices     []string `json:"devices,omitempty"`
	GIDs        []int    `json:"gids,omitempty"`
	Enabled     bool     `json:"enabled"`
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

func (s *server) stackEngine(st *stack.Stack) string {
	if st != nil {
		if eng := st.EngineName(); eng != "" {
			return eng
		}
		if strings.TrimSpace(st.Director) != "" {
			return "director"
		}
	}
	if s != nil {
		if eng := s.defaultEngine(); eng != "" {
			return eng
		}
	}
	return "podman"
}

// gpuSupportedForEngine reports whether host GPU render-node passthrough is
// supported for eng on this host OS. Linux Podman uses direct /dev/dri mounts,
// FreeBSD AppJail uses per-jail devfs rules, and FreeBSD Podman uses fjordd's
// CDI spec (/var/run/cdi/fjord-gpu.json) so ocijail exposes /dev/dri/renderD*
// and mode 0660 /dev/drm/<N> per container.
func (s *server) gpuSupportedForEngine(eng string) (bool, string) {
	return true, ""
}

func (s *server) buildGPUPlan(cfg *stack.GPUConfig, enabled bool, info doctor.GPUInfo, eng string) *gpuPlan {
	plan := buildGPUPlan(cfg, enabled, info)
	if plan == nil {
		return nil
	}
	if ok, reason := s.gpuSupportedForEngine(eng); !ok {
		plan.Available = false
		plan.Mismatch = reason
	}
	return plan
}

// hasDirectorGPU reports whether any service in appjail-director.yml has a
// devfs device rule exposing /dev/dri or /dev/drm.
func hasDirectorGPU(directorYML string) bool {
	if strings.TrimSpace(directorYML) == "" {
		return false
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(directorYML), &doc); err != nil {
		return false
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return false
	}
	root := doc.Content[0]
	for _, name := range directorServiceNames(root) {
		svc := directorService(root, name)
		if svc == nil {
			continue
		}
		for i := 0; i+1 < len(svc.Content); i += 2 {
			if svc.Content[i].Value != "options" || svc.Content[i+1].Kind != yaml.SequenceNode {
				continue
			}
			for _, n := range svc.Content[i+1].Content {
				if n.Kind == yaml.MappingNode && len(n.Content) >= 2 && n.Content[0].Value == "device" {
					r := strings.TrimSpace(n.Content[1].Value)
					if isAppJailGPUDevfsRule(r) || r == "path dri" || r == "path drm" || strings.HasPrefix(r, "path dri/") {
						return true
					}
				}
			}
		}
	}
	return false
}

func stackHasGPUOnDisk(st *stack.Stack) bool {
	if st == nil {
		return false
	}
	if strings.TrimSpace(st.Director) != "" {
		return hasDirectorGPU(st.Director)
	}
	return composepkg.HasServiceGPU(st.Compose)
}

func (s *server) resolveStackGPUConfig(ctx context.Context, st *stack.Stack) *stack.GPUConfig {
	if st == nil || st.State == nil {
		return nil
	}
	if st.State.GPU != nil {
		return st.State.GPU
	}
	if st.State.PersistentJail || st.State.Origin.AppID == "" || s == nil {
		return nil
	}
	raw, err := s.originManifest(ctx, st)
	if err != nil {
		return nil
	}
	m, err := manifest.Parse(string(raw))
	if err != nil || m.Hardware == nil || m.Hardware.GPU == nil {
		return nil
	}
	return stackGPUFromManifest(m.Hardware.GPU)
}

func (s *server) stackGPUView(ctx context.Context, st *stack.Stack) *gpuPlan {
	if st == nil || st.State == nil || st.State.PersistentJail {
		return nil
	}
	enabled := stackHasGPUOnDisk(st)
	cfg := s.resolveStackGPUConfig(ctx, st)
	if cfg == nil && !enabled {
		return nil
	}
	if cfg == nil {
		cfg = &stack.GPUConfig{Mode: "optional"}
	}
	plan := s.buildGPUPlan(cfg, enabled, detectGPUFn(), s.stackEngine(st))
	if plan != nil {
		plan.HintPending = enabled && strings.TrimSpace(plan.Hint) != "" && st.State.HasPendingHint(stack.HintGPU)
	}
	return plan
}

// stackDismissHint serves POST /api/stacks/<name>/hints/dismiss with
// {"id": "gpu"} so a post-install setup banner stays dismissed across
// reloads and browsers while remaining readable under Settings.
func (s *server) stackDismissHint(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, err := s.manager.Get(name); err != nil {
		http.Error(w, "Stack not found", http.StatusNotFound)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !stack.ValidHintID(req.ID) {
		http.Error(w, "valid hint id required", http.StatusBadRequest)
		return
	}
	if err := s.manager.UpdateState(name, func(st *stack.State) *stack.State {
		if st == nil || !st.DismissPendingHint(req.ID) {
			return nil
		}
		return st
	}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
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
	cfg := s.resolveStackGPUConfig(r.Context(), st)
	if cfg == nil {
		cfg = &stack.GPUConfig{Mode: "optional"}
	}
	eng := s.stackEngine(st)
	supported, unsupReason := s.gpuSupportedForEngine(eng)
	info := detectGPUFn()
	if req.Enabled {
		if !supported {
			http.Error(w, unsupReason, http.StatusConflict)
			return
		}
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
	} else if cfg.Mode == "required" && supported {
		http.Error(w, "required host GPU cannot be disabled for this app", http.StatusConflict)
		return
	}

	env := st.EnvMap()
	var changed []string
	if strings.TrimSpace(st.Compose) != "" {
		if req.Enabled {
			if err := s.ensureFreeBSDGPUCDI(info, eng); err != nil {
				http.Error(w, "configure GPU CDI spec: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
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
	hintPending := req.Enabled && strings.TrimSpace(cfg.Hint) != ""
	if err := s.manager.UpdateState(name, func(cur *stack.State) *stack.State {
		if cur == nil {
			cur = &stack.State{}
		}
		cur.GPUEnabled = req.Enabled
		cur.GPU = cfg
		if hintPending {
			cur.AddPendingHint(stack.HintGPU)
		} else {
			cur.DismissPendingHint(stack.HintGPU)
		}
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
	plan := s.buildGPUPlan(cfg, req.Enabled, info, eng)
	if plan != nil {
		plan.HintPending = hintPending
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(plan)
}
