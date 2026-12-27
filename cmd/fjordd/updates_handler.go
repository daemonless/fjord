package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
	"github.com/daemonless/fjord/pkg/updates"
)

// updateServices is a stack's services as the update check needs them: each
// image with its ${VAR}s expanded against the .env -- refs like
// "immich-server:${IMMICH_TAG:-latest}" are unresolvable at the registry
// otherwise -- and the digest its container is actually running.
//
// An engine that cannot report running images leaves Running empty, and the
// check falls back to comparing the local tag.
func (s *server) updateServices(ctx context.Context, st *stack.Stack) []updates.Service {
	if st != nil && st.State != nil && st.State.PersistentJail {
		return nil
	}
	list, _ := composepkg.ServiceImageList(st.Compose)
	env := st.EnvMap()
	running := map[string]engine.RunningImage{}
	if ris, err := s.backendFor(st).RunningImages(ctx, st); err == nil {
		for _, ri := range ris {
			running[ri.Service] = ri
		}
	}
	out := make([]updates.Service, 0, len(list))
	seen := map[string]bool{}
	for _, si := range list {
		seen[si.Service] = true
		out = append(out, updates.Service{
			Name:    si.Service,
			Image:   composepkg.ExpandEnv(si.Image, env),
			Running: running[si.Service].Digest,
			Known:   running[si.Service].Digests,
		})
	}
	// A service the compose names no image for, but whose engine knows what
	// it runs: an appjail director stack names makejails, not images, so the
	// ref the jail was built from is the only image there is to check.
	// What the director says it runs wins over what the jail was built from:
	// a rollback pins the director to a digest, and buildah reports the tag.
	for _, ri := range running {
		if !seen[ri.Service] && ri.Ref != "" {
			img := ri.Ref
			if d := directorImage(st, ri.Service); d != "" {
				img = composepkg.ExpandEnv(d, env)
			}
			out = append(out, updates.Service{Name: ri.Service, Image: img, Running: ri.Digest, Known: ri.Digests})
		}
	}
	extra := out[len(list):] // map order is random; keep the panel's rows stable
	sort.Slice(extra, func(i, j int) bool { return extra[i].Name < extra[j].Name })
	return out
}

// fleetUpdates is a cached fleet-wide update check. Registry lookups are slow
// and rate-limited, so results are cached and refreshed in the background
// (single-flight); readers always get the current cache immediately.
type fleetUpdates struct {
	mu         sync.Mutex
	results    map[string]updates.Status
	checkedAt  time.Time
	refreshing bool
	rerun      bool // another refresh was requested while one was in flight (e.g. checkStopped turned on)
	// touched is when each stack's entry was last replaced or dropped
	// outside a refresh. A refresh checks stacks one by one for minutes; an
	// update that finished meanwhile had its "behind" written straight back
	// by the swap, and the badge stayed for the whole TTL.
	touched map[string]time.Time
}

const fleetCacheTTL = 30 * time.Minute

// runFleetScheduler refreshes the cached fleet update status in the background
// when it expires, so the cache stays warm even when no browser has polled
// GET /api/updates yet.
func runFleetScheduler(s *server) {
	for {
		s.fleet.mu.Lock()
		stale := time.Since(s.fleet.checkedAt) > fleetCacheTTL
		if stale && !s.fleet.refreshing {
			s.fleet.refreshing = true
			go s.refreshFleet()
		}
		s.fleet.mu.Unlock()
		select {
		case <-daemonCtx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
	}
}

// fleetResponse is the /api/updates wire format.
type fleetResponse struct {
	Stacks     map[string]updates.Status `json:"stacks"`
	CheckedAt  string                    `json:"checkedAt,omitempty"`
	Refreshing bool                      `json:"refreshing"`
}

// handleUpdates serves the cached fleet-wide update state on GET, and starts
// a daemon-side update of the stacks with available updates on POST. A stale
// cache (or ?refresh=1) kicks a background refresh; GET never blocks on the
// registry.
func (s *server) handleUpdates(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.handleUpdateAll(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	checkStopped := loadSettings(s.fjordRoot).CheckStoppedUpdates
	s.fleet.mu.Lock()
	stale := time.Since(s.fleet.checkedAt) > fleetCacheTTL
	if (stale || r.URL.Query().Get("refresh") == "1") && !s.fleet.refreshing {
		s.fleet.refreshing = true
		go s.refreshFleet()
	}
	resp := fleetResponse{Stacks: s.fleet.current(s.manager, checkStopped), Refreshing: s.fleet.refreshing}
	if !s.fleet.checkedAt.IsZero() {
		resp.CheckedAt = s.fleet.checkedAt.UTC().Format(time.RFC3339)
	}
	s.fleet.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleUpdateAll locks every target stack that has an image update ready
// (or the named stacks when {"stacks": [...]} is given) and updates them one
// after another in the daemon, so closing the browser changes nothing about
// what runs. Version upgrades ("upgrade") are left to their own stack page,
// as they rewrite the tag in the compose.
func (s *server) handleUpdateAll(w http.ResponseWriter, r *http.Request) {
	trigger := triggerOf(r)
	var req struct {
		Stacks []string `json:"stacks"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
			http.Error(w, "invalid JSON payload", http.StatusBadRequest)
			return
		}
	}
	for _, name := range req.Stacks {
		if !stack.ValidName(name) {
			http.Error(w, "invalid stack name: "+name, http.StatusBadRequest)
			return
		}
		if _, err := s.manager.Get(name); err != nil {
			http.Error(w, "Stack not found: "+name, http.StatusNotFound)
			return
		}
	}

	checkStopped := loadSettings(s.fjordRoot).CheckStoppedUpdates
	s.fleet.mu.Lock()
	cached := s.fleet.current(s.manager, checkStopped)
	s.fleet.mu.Unlock()

	var targets []string
	if len(req.Stacks) > 0 {
		for _, name := range req.Stacks {
			if !slices.Contains(targets, name) {
				targets = append(targets, name)
			}
		}
	} else {
		stacks, err := s.manager.List()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, st := range stacks {
			if cached[st.Name].State == "available" {
				targets = append(targets, st.Name)
			}
		}
	}

	type retagStep struct {
		service string
		tag     string
	}
	type queuedStack struct {
		name     string
		unlock   func()
		services []string
		retags   []retagStep
	}
	var queued []queuedStack
	updating := make([]string, 0, len(targets))
	skipped := []string{}
	for _, name := range targets {
		st, err := s.manager.Get(name)
		if err != nil || (!checkStopped && st.LeftStopped()) {
			skipped = append(skipped, name)
			continue
		}
		var svcs []string
		var retags []retagStep
		perSvc := s.backendFor(st).Capabilities().UpdateServices
		for _, sv := range cached[name].Services {
			if sv.State == "upgrade" && sv.NewTag != "" {
				retags = append(retags, retagStep{service: sv.Service, tag: sv.NewTag})
			}
			if perSvc && (sv.State == "available" || (sv.State == "upgrade" && sv.NewTag != "")) {
				svcs = append(svcs, sv.Service)
			}
		}
		if len(retags) == 0 && cached[name].State == "upgrade" && cached[name].NewTag != "" {
			retags = append(retags, retagStep{tag: cached[name].NewTag})
		}
		unlock, ok := lockStackAs(name, "update")
		if !ok {
			skipped = append(skipped, name)
			continue
		}
		queued = append(queued, queuedStack{name: name, unlock: unlock, services: svcs, retags: retags})
		updating = append(updating, name)
	}

	if len(queued) > 0 {
		items := make([]bgJobItem, len(queued))
		for i, q := range queued {
			items[i] = bgJobItem{Name: q.name, Status: "queued"}
		}
		jobID := s.jobs.start("update-all", "Updating apps", true, "Updating", items)
		go func() {
			updated, failed := 0, 0
			stoppedEarly := false
			for i, q := range queued {
				if stopping.Load() || s.jobs.isStopping(jobID) {
					stoppedEarly = true
					for _, rem := range queued[i:] {
						s.jobs.recordItem(jobID, rem.name, "skipped", "Stopped")
						rem.unlock()
					}
					break
				}
				s.jobs.setPhase(jobID, q.name, "Updating", 0, 0)
				started := time.Now()
				var retagErr error
				for _, rt := range q.retags {
					if err := s.retagForUpdate(q.name, rt.service, rt.tag); err != nil {
						retagErr = err
						break
					}
				}
				if retagErr != nil {
					stream := errorStream("retag for update failed: " + retagErr.Error())
					io.Copy(io.Discard, s.recordOutcome(q.name, "update", newNote(history.Update, trigger, q.services...), stream))
					stream.Close()
					q.unlock()
					failed++
					s.jobs.recordItem(jobID, q.name, "failed", history.FirstLine(retagErr.Error()))
					continue
				}
				s.runDetachedUpdate(q.name, q.services, trigger)
				q.unlock()
				if state, _ := s.manager.LoadState(q.name); state != nil && state.LastFailure != nil && !state.LastFailure.At.Before(started) {
					failed++
					s.jobs.recordItem(jobID, q.name, "failed", history.FirstLine(state.LastFailure.Message))
				} else {
					updated++
					s.jobs.recordItem(jobID, q.name, "done", "Updated")
				}
			}
			switch {
			case stoppedEarly:
				s.jobs.finish(jobID, "stopped", fmt.Sprintf("Stopped after updating %d of %d apps", updated, len(queued)))
			case failed > 0:
				s.jobs.finish(jobID, "failed", fmt.Sprintf("Updated %d of %d apps; %d failed", updated, len(queued), failed))
			default:
				s.jobs.finish(jobID, "done", fmt.Sprintf("Updated %d of %d apps", updated, len(queued)))
			}
		}()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		Updating []string `json:"updating"`
		Skipped  []string `json:"skipped,omitempty"`
	}{Updating: updating, Skipped: skipped})
}

// refreshFleet re-checks every stack against the registry, then swaps the
// cache in one shot. Serial on purpose: gentle on the registry.
func (s *server) refreshFleet() {
	for {
		started := time.Now()
		checkStopped := loadSettings(s.fjordRoot).CheckStoppedUpdates
		results := map[string]updates.Status{}
		if stacks, err := s.manager.List(); err == nil {
			for _, st := range stacks {
				if !checkStopped && st.LeftStopped() {
					continue
				}
				full, err := s.manager.Get(st.Name)
				if err != nil {
					continue
				}
				// Re-check in case the stack was stopped while earlier stacks were queried.
				if !checkStopped && full.LeftStopped() {
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				up := updates.Check(ctx, s.backendFor(full), s.updateServices(ctx, full), s.schemeFor)
				s.markCandidates(up)
				results[st.Name] = s.applyAutoHold(ctx, full.State, up)
				cancel()
			}
		}
		s.fleet.mu.Lock()
		s.fleet.swap(results, started)
		s.fleet.checkedAt = time.Now()
		again := s.fleet.rerun
		s.fleet.rerun = false
		if !again {
			s.fleet.refreshing = false
		}
		s.fleet.mu.Unlock()
		if s.events != nil {
			s.events.publish([]byte(`{"type":"fleet-updates"}`))
		}
		if !again {
			return
		}
	}
}

// current returns the cached results restricted to stacks that still exist
// (and, unless checkStopped is true, omitting intentionally stopped stacks),
// so a deleted or stopped stack's "update available" doesn't linger until the
// next refresh. Caller holds mu.
func (f *fleetUpdates) current(m *stack.Manager, checkStopped bool) map[string]updates.Status {
	stacks, err := m.List()
	if err != nil {
		return f.results
	}
	out := make(map[string]updates.Status, len(f.results))
	for _, st := range stacks {
		if !checkStopped && st.LeftStopped() {
			continue
		}
		if r, ok := f.results[st.Name]; ok {
			out[st.Name] = r
		}
	}
	return out
}

// forget drops a stack from the cache (on delete, and after up/update).
func (f *fleetUpdates) forget(name string) {
	f.mu.Lock()
	delete(f.results, name)
	f.touch(name)
	f.mu.Unlock()
}

// put stores a stack's fresh check -- the stack page's own, which is newer
// than whatever the last fleet refresh saw.
func (f *fleetUpdates) put(name string, st updates.Status) {
	f.mu.Lock()
	if f.results == nil {
		f.results = map[string]updates.Status{}
	}
	f.results[name] = st
	f.touch(name)
	f.mu.Unlock()
}

// swap installs a refresh's results, except for stacks changed since it
// started: those keep what they have now (or stay dropped). Caller holds mu.
func (f *fleetUpdates) swap(results map[string]updates.Status, started time.Time) {
	for name, at := range f.touched {
		if !at.After(started) {
			continue
		}
		if cur, ok := f.results[name]; ok {
			results[name] = cur
		} else {
			delete(results, name)
		}
	}
	f.touched = nil
	f.results = results
}

// touch records an out-of-refresh change. Caller holds mu.
func (f *fleetUpdates) touch(name string) {
	if f.touched == nil {
		f.touched = map[string]time.Time{}
	}
	f.touched[name] = time.Now()
}

// retagForUpdate rewrites a service's tag before an explicitly requested
// update from the Update all review panel.
func (s *server) retagForUpdate(name, service, tag string) error {
	if tag == "" {
		return nil
	}
	st, err := s.manager.Get(name)
	if err != nil {
		return err
	}
	if service != "" && st.Director != "" && composeImage(st.Compose, service) == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return s.directorSetTag(ctx, st, service, tag, false)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if why := s.noBuildForRetagOn(ctx, st.Compose, service, tag, st.EngineName()); why != "" {
		return fmt.Errorf("%s", why)
	}
	newCompose, newEnv, err := retag(st.Compose, st.Env, service, tag)
	if err != nil {
		return err
	}
	newCompose = s.ensureLinuxPlatforms(ctx, newCompose, envMap(newEnv), st.EngineName())
	_, err = s.manager.Update(name, func(fresh *stack.Stack) error {
		fresh.Compose, fresh.Env = newCompose, newEnv
		var only []string
		if service != "" {
			only = []string{service}
		}
		return directorFollowsCompose(fresh, only)
	})
	return err
}
