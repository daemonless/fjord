package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine/podman"
)

// Condition is something wrong right now on the host, engine, or network,
// detected by fjord and cleared automatically when no longer true.
type Condition struct {
	ID          string   `json:"id"`
	Severity    string   `json:"severity"` // "critical" | "warning"
	Scope       string   `json:"scope"`    // "host" | "engine" | "network"
	Engine      string   `json:"engine,omitempty"`
	Title       string   `json:"title"`
	Detail      string   `json:"detail,omitempty"`
	Why         string   `json:"why,omitempty"`
	Action      string   `json:"action,omitempty"`
	Commands    []string `json:"commands,omitempty"`
	Fix         string   `json:"fix,omitempty"`
	Installable bool     `json:"installable,omitempty"`
	// OnHost: only a browser running on this host is shown it.
	OnHost bool   `json:"onHost,omitempty"`
	Since  string `json:"since"`
}

// conditionsState caches the active conditions from the background doctor loop
// so GET /api/conditions never runs probes on a read path.
type conditionsState struct {
	mu         sync.Mutex
	active     []Condition
	since      map[string]time.Time
	checkedAt  time.Time
	pkgMod     time.Time
	appDataSig string
	wake       chan struct{}
}

func newConditionsState() *conditionsState {
	return &conditionsState{
		active: []Condition{},
		since:  map[string]time.Time{},
		wake:   make(chan struct{}, 1),
	}
}

// conditionScope maps a doctor check to its scope ("host", "engine", "network").
func conditionScope(r doctor.Result) string {
	if r.Group == "networking" {
		return "network"
	}
	if r.Engine != "" {
		return "engine"
	}
	return "host"
}

// conditionTitle gives a human-readable sentence for the condition banner.
func conditionTitle(r doctor.Result) string {
	switch r.ID {
	case "podman-stale":
		if strings.Contains(r.Detail, "network backend") {
			return "Podman's API service is running with an old network backend"
		}
		return "Podman's API service is running an old version"
	case "socket":
		return "Podman's API socket is not answering"
	case "fjordd-outdated":
		return "fjordd was updated on disk and needs a restart"
	case "hostname-taken":
		return "This host's name resolves to another address in DNS"
	case "storage-low":
		return "Free disk space on the storage root is low"
	case "appjail-dns":
		return "AppJail jail name resolution is not answering"
	case "dns-port":
		return "Podman's DNS server is blocked from port 53"
	case "dnsname":
		return "Container name resolution is not installed"
	case "fdescfs":
		return "fdescfs is not mounted on /dev/fd"
	case "pf":
		return "Podman's pf firewall anchors are not active"
	case "appjail-pf":
		return "AppJail's pf firewall anchors are not active"
	case "dhcp-default":
		return "Host DHCP is running on every container interface"
	case "pf-local":
		return "Apps do not open at localhost on this host"
	case "app-data-zfs":
		return "Default App data folder is not on a ZFS dataset"
	}
	return r.Name
}

// conditionsFromChecks turns a doctor report into sorted active conditions,
// keeping the first-seen timestamp for any condition that stays active across
// runs and dropping timestamps for conditions that cleared.
func conditionsFromChecks(checks []doctor.Result, since map[string]time.Time, now time.Time) ([]Condition, map[string]time.Time) {
	nextSince := make(map[string]time.Time, len(checks))
	out := make([]Condition, 0)
	for _, c := range checks {
		if c.Optional && !c.OnHost && c.ID != "app-data-zfs" {
			continue
		}
		if c.Status != doctor.Fail && c.Status != doctor.Warn {
			continue
		}
		// An un-scoped engine check (Engine == "") warns on a host that may
		// not use that engine; only report it when the engine is active,
		// which the caller filters via Config.Engines.
		sev := "warning"
		if c.Status == doctor.Fail {
			sev = "critical"
		}
		t, ok := since[c.ID]
		if !ok || t.IsZero() {
			t = now
		}
		nextSince[c.ID] = t
		out = append(out, Condition{
			ID:          c.ID,
			Severity:    sev,
			Scope:       conditionScope(c),
			Engine:      c.Engine,
			Title:       conditionTitle(c),
			Detail:      c.Detail,
			Why:         c.Why,
			Action:      c.Action,
			Commands:    c.Commands,
			Fix:         c.Fix,
			Installable: c.Installable,
			OnHost:      c.OnHost,
			Since:       t.UTC().Format(time.RFC3339),
		})
	}
	slices.SortStableFunc(out, func(a, b Condition) int {
		if a.Severity != b.Severity {
			if a.Severity == "critical" {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nextSince
}

// conditionsChanged reports whether the active condition list changed in a way
// browsers care about.
func conditionsChanged(a, b []Condition) bool {
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Severity != b[i].Severity || a[i].Detail != b[i].Detail || a[i].Installable != b[i].Installable {
			return true
		}
	}
	return false
}

const (
	conditionsPollInterval = 5 * time.Minute
	conditionsPkgWatchTick = 15 * time.Second
	pkgDBPath              = "/var/db/pkg/local.sqlite"
)

func pkgDBModTime() time.Time {
	fi, err := os.Stat(pkgDBPath)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// appDataMountSig returns a cheap stat signature (path + filesystem device ID)
// for the default App data folder so mounting or creating a ZFS dataset in an
// SSH shell wakes the condition loop within seconds instead of waiting 5m.
func (s *server) appDataMountSig() string {
	locs := s.appDataLocations()
	if len(locs) == 0 || locs[0] == "" {
		return ""
	}
	fi, err := os.Stat(locs[0])
	if err != nil {
		return "missing:" + locs[0]
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("%s:%d", locs[0], uint64(st.Dev))
	}
	return "present:" + locs[0]
}

func (s *server) hasActiveCondition(id string) bool {
	if s.conds == nil {
		return false
	}
	s.conds.mu.Lock()
	defer s.conds.mu.Unlock()
	for _, c := range s.conds.active {
		if c.ID == id {
			return true
		}
	}
	return false
}

// triggerConditions schedules an immediate background condition check (used
// when an operation hits a known runtime error such as a stale podman socket).
func (s *server) triggerConditions() {
	if s.conds == nil {
		return
	}
	select {
	case s.conds.wake <- struct{}{}:
	default:
	}
}

func isKnownEngine(id string) bool {
	_, ok := descriptor(id)
	return ok
}

// refreshConditions runs the doctor checks for the active engines, updates the
// cached condition list, and publishes an SSE event if the list changed.
func (s *server) refreshConditions(ctx context.Context) []Condition {
	if s.conds == nil {
		return nil
	}
	engines := s.engineNames()
	if len(engines) == 0 {
		engines = s.doctorEngines()
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	appData := ""
	if locs := s.appDataLocations(); len(locs) > 0 {
		appData = locs[0]
	}
	report := doctor.Run(cctx, doctor.Config{Engines: engines, FjordRoot: s.fjordRoot, AppData: appData})
	return s.applyConditionsReport(engines, report)
}

// applyConditionsReport updates the cached condition list from a completed
// doctor report and publishes an SSE update when the list changed. Called both
// by the background loop and by GET /api/setup so System -> Re-check clears
// stale banners immediately instead of waiting for the next 5-minute poll.
func (s *server) applyConditionsReport(engines []string, report doctor.Report) []Condition {
	if s.conds == nil {
		return nil
	}
	// Filter out an un-scoped engine check when that engine is not one of the
	// active engines on this host, so a single-engine host does not get a
	// banner about an optional engine.
	filtered := make([]doctor.Result, 0, len(report.Checks))
	for _, ch := range report.Checks {
		if isKnownEngine(ch.ID) && !slices.Contains(engines, ch.ID) {
			continue
		}
		filtered = append(filtered, ch)
	}

	now := time.Now()
	s.conds.mu.Lock()
	prev := s.conds.active
	active, nextSince := conditionsFromChecks(filtered, s.conds.since, now)
	s.conds.active = active
	s.conds.since = nextSince
	s.conds.checkedAt = now
	s.conds.pkgMod = pkgDBModTime()
	s.conds.appDataSig = s.appDataMountSig()
	changed := conditionsChanged(prev, active)
	s.conds.mu.Unlock()

	if changed {
		s.publishConditions(active)
	}
	return active
}

// publishConditions sends the banners every open page should now show.
func (s *server) publishConditions(active []Condition) {
	if s.events == nil {
		return
	}
	if b, err := json.Marshal(map[string]any{
		"type":       "conditions",
		"conditions": s.unmuted(active),
	}); err == nil {
		s.events.publish(b)
	}
}

// unmuted drops the conditions whose banner the operator turned off. The
// check itself stays on the System page with its real status.
func (s *server) unmuted(list []Condition) []Condition {
	muted := loadSettings(s.fjordRoot).MutedChecks
	out := make([]Condition, 0, len(list))
	for _, c := range list {
		if !slices.Contains(muted, c.ID) {
			out = append(out, c)
		}
	}
	return out
}

// handleConditionsMute turns one check's banner off or back on, for every
// browser: POST {"id": "pf-local", "muted": true}.
func (s *server) handleConditionsMute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID    string `json:"id"`
		Muted bool   `json:"muted"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	err := updateSettings(s.fjordRoot, func(st *savedSettings) {
		st.MutedChecks = slices.DeleteFunc(st.MutedChecks, func(id string) bool { return id == req.ID })
		if req.Muted {
			st.MutedChecks = append(st.MutedChecks, req.ID)
		}
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if s.conds != nil {
		s.conds.mu.Lock()
		active := slices.Clone(s.conds.active)
		s.conds.mu.Unlock()
		s.publishConditions(active)
	}
	w.WriteHeader(http.StatusNoContent)
}

// runConditionsLoop periodically evaluates doctor checks and watches
// /var/db/pkg/local.sqlite so a `pkg upgrade` triggers a check within seconds.
func (s *server) runConditionsLoop() {
	s.refreshConditions(daemonCtx)
	tick := time.NewTicker(conditionsPkgWatchTick)
	defer tick.Stop()
	lastFull := time.Now()
	for {
		select {
		case <-daemonCtx.Done():
			return
		case <-s.conds.wake:
			s.refreshConditions(daemonCtx)
			lastFull = time.Now()
		case <-tick.C:
			if doctor.Installing() {
				continue
			}
			mod := pkgDBModTime()
			sig := s.appDataMountSig()
			s.conds.mu.Lock()
			prevMod := s.conds.pkgMod
			prevSig := s.conds.appDataSig
			s.conds.mu.Unlock()
			if (!mod.IsZero() && !mod.Equal(prevMod)) || (sig != "" && sig != prevSig) || time.Since(lastFull) >= conditionsPollInterval {
				s.refreshConditions(daemonCtx)
				lastFull = time.Now()
			}
		}
	}
}

// handleConditions serves GET /api/conditions from the cache.
func (s *server) handleConditions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var list []Condition
	var checkedAt time.Time
	if s.conds != nil {
		s.conds.mu.Lock()
		list = slices.Clone(s.conds.active)
		checkedAt = s.conds.checkedAt
		s.conds.mu.Unlock()
	}
	list = s.unmuted(list)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"conditions": list,
		"checkedAt":  rfc3339OrEmpty(checkedAt),
	})
}

// handleConditionsFix runs a condition's installer, then re-runs its check to
// prove the fix worked before reporting "fixed".
func (s *server) handleConditionsFix(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID       string `json:"id"`
		TimeZone string `json:"timezone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)
	defer cancel()
	appData := ""
	if locs := s.appDataLocations(); len(locs) > 0 {
		appData = locs[0]
	}
	cfg := doctor.Config{Engines: s.doctorEngines(), FjordRoot: s.fjordRoot, AppData: appData, TimeZone: req.TimeZone}
	var out bytes.Buffer
	installErr := doctor.Install(ctx, cfg, req.ID, &out)
	podman.ForgetNetworkBackend()
	s.registerNewEngines()

	// Always re-run the check to verify the outcome before claiming it is fixed.
	checkCtx, checkCancel := context.WithTimeout(ctx, 10*time.Second)
	res, ok := doctor.RunOne(checkCtx, cfg, req.ID)
	checkCancel()
	s.refreshConditions(ctx)

	fixed := installErr == nil && ok && res.Status == doctor.OK
	if fixed {
		log.Printf("conditions: fixed and verified %q", req.ID)
	} else if installErr != nil {
		log.Printf("conditions: fix %q failed: %v", req.ID, installErr)
	} else {
		log.Printf("conditions: fix %q ran, but check is still %s (%s)", req.ID, res.Status, res.Detail)
	}

	errMsg := ""
	if installErr != nil {
		errMsg = installErr.Error()
	} else if !fixed {
		errMsg = cmp.Or(strings.TrimSpace(res.Detail), fmt.Sprintf("check %s is still %s after running the fix", req.ID, res.Status))
	}

	w.Header().Set("Content-Type", "application/json")
	if !fixed {
		w.WriteHeader(http.StatusUnprocessableEntity)
	}
	json.NewEncoder(w).Encode(map[string]any{
		"fixed":  fixed,
		"status": res.Status,
		"detail": res.Detail,
		"output": out.String(),
		"error":  errMsg,
	})
}
