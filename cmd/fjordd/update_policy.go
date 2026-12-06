package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/registry"
	"github.com/daemonless/fjord/pkg/stack"
	"github.com/daemonless/fjord/pkg/updates"
)

// candidateKey names what an update would install, for the first-seen table:
// the registry digest of a moved tag, or repo:tag for a newer version.
func candidateKey(state, image, latest, newTag string) string {
	switch state {
	case "available":
		return latest
	case "upgrade":
		if newTag != "" {
			return registry.Repo(image) + ":" + newTag
		}
	}
	return ""
}

func trimDockerHubPrefix(ref string) string {
	ref = strings.TrimPrefix(ref, "docker.io/")
	return strings.TrimPrefix(ref, "library/")
}

// isCandidateHeld reports whether heldVal matches the pending update on sv.
func isCandidateHeld(ctx context.Context, heldVal string, sv updates.ServiceStatus) bool {
	if heldVal == "" {
		return false
	}
	if key := candidateKey(sv.State, sv.Image, sv.Latest, sv.NewTag); key != "" {
		if heldVal == key || (!strings.HasPrefix(heldVal, "sha256:") && trimDockerHubPrefix(heldVal) == trimDockerHubPrefix(key)) {
			return true
		}
	}
	if sv.State == "available" && strings.HasPrefix(heldVal, "sha256:") && sv.Latest != "" {
		return platformOf(ctx, sv.Image, sv.Latest) == heldVal
	}
	return false
}

// applyAutoHold marks services whose pending update matches state.AutoHold as
// "held" and recomputes the top-level stack summary, so skipped builds neither
// show as pending updates nor get pulled by Update all until a newer release
// arrives or the hold is cleared.
func (s *server) applyAutoHold(ctx context.Context, state *stack.State, st updates.Status) updates.Status {
	if state == nil || len(state.AutoHold) == 0 || len(st.Services) == 0 {
		return st
	}
	changed := false
	services := make([]updates.ServiceStatus, len(st.Services))
	copy(services, st.Services)
	for i := range services {
		sv := &services[i]
		if (sv.State == "available" || sv.State == "upgrade") && isCandidateHeld(ctx, state.AutoHold[sv.Service], *sv) {
			sv.State = "held"
			changed = true
		}
	}
	if !changed {
		return st
	}
	st.Services = services
	updates.Summarise(&st)
	return st
}

// markCandidates records every pending update in a check as seen.
func (s *server) markCandidates(st updates.Status) {
	for _, sv := range st.Services {
		s.seen.Mark(candidateKey(sv.State, sv.Image, sv.Latest, sv.NewTag))
	}
}

// policyFor is a service's policy: its own override, else the stack's.
func policyFor(state *stack.State, service string) updates.Policy {
	if state == nil {
		return updates.Off
	}
	raw := state.UpdatePolicy
	if o, ok := state.ServicePolicy[service]; ok {
		raw = o
	}
	p, _ := updates.ParsePolicy(raw)
	return p
}

// verdict is what auto-update would do with one service's pending update.
func (s *server) verdict(st *stack.Stack, service, image string, class updates.Class, key string) updates.Verdict {
	state, _ := s.manager.LoadState(st.Name)
	return updates.Decide(policyFor(state, service), updates.Candidate{
		Class:      class,
		FirstSeen:  s.seen.Mark(key),
		Dependency: len(composepkg.WithDependents(st.Compose, []string{service})) > 1,
		DataMajor:  updates.DataTiedToMajor(registry.Repo(image)),
	}, time.Now())
}

// stackPolicy sets a stack's update policy: POST .../policy
// {"policy": "rebuilds", "services": {"database": "rebuilds"}}.
func (s *server) stackPolicy(w http.ResponseWriter, r *http.Request, name string) {
	var req struct {
		Policy   string            `json:"policy"`
		Services map[string]string `json:"services"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", 400)
		return
	}
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}
	if _, ok := updates.ParsePolicy(req.Policy); !ok {
		http.Error(w, "unknown policy "+req.Policy+": off, notify, rebuilds, patch, minor or all", 400)
		return
	}
	known, _ := composepkg.ServiceImageList(st.Compose)
	for svc, p := range req.Services {
		if _, ok := updates.ParsePolicy(p); !ok {
			http.Error(w, "unknown policy "+p+" for "+svc, 400)
			return
		}
		found := false
		for _, si := range known {
			found = found || si.Service == svc
		}
		if !found {
			http.Error(w, name+" has no service "+svc, 400)
			return
		}
	}
	if err := s.manager.SetUpdatePolicy(name, req.Policy, req.Services); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
