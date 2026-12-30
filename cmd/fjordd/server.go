package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	"github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

// server bundles the daemon's dependencies so handlers are methods instead of
// closures over main(). Handlers stay runtime-agnostic: everything they know
// about the container runtime comes through engine.Backend.
type server struct {
	// syncing holds the stacks whose names are being re-pointed (syncTargets),
	// and pendingSync marks stacks that received another update mid-flight.
	syncMu      sync.Mutex
	syncing     map[string]bool
	pendingSync map[string]bool
	// platformsFn answers what a tag is built for; nil = the registry.
	platformsFn func(ctx context.Context, image, tag string) ([]string, error)
	// checkOneFn evaluates a doctor check by ID; nil = doctor.RunOne.
	checkOneFn func(ctx context.Context, cfg doctor.Config, id string) (doctor.Result, bool)
	manager    *stack.Manager
	pending    pendingMarks
	// The engine registry is swapped whole by rebuildBackends (an Extensions
	// toggle) while other requests read it; mu makes that a clean handoff.
	mu       sync.RWMutex
	backends map[string]engine.Backend // available runtimes, keyed by engine name
	// What this fjord last told a names provider about itself (sayHello),
	// and the address the browser last reached fjord on, for that.
	helloMu        sync.Mutex
	hello          string
	origin         string
	hostAllow      *dynamicHostAllow // runtime Host allowlist (updated when SelfHTTPS is published)
	selfHTTPS      selfHTTPSState    // runtime Self-HTTPS / 60s RequireHTTPS confirmation state
	defEngine      string            // default engine for new installs
	cat            *catalog.Cache
	fjordRoot      string            // parent of the stacks dir; provisioned volumes live here
	hist           *history.Log      // what happened to each stack; nil in tests that don't need it
	stacksDir      string            // reported by /api/about
	listenAddr     string            // reported by /api/about
	fleet          fleetUpdates      // cached fleet-wide update state
	seen           *firstSeen        // when each update candidate was first seen (soak)
	auto           *autoState        // automatic updates: running, last run (autoupdate.go)
	rpSched        *rpScheduleState  // daily restore points scheduler state (restore_points_schedule.go)
	migrateAll     migrateAllTracker // daemon-owned bulk Move to dataset progress (migrate_dataset.go)
	jobs           *jobHub           // unified daemon-owned background job status (jobs.go)
	maint          maintenanceState  // in-flight cleanup and leftover deletions
	live           *liveStatus       // status for the pages, never waiting long on the engine
	events         *eventHub         // SSE pub/sub; fed by runEventLoop
	auth           *authGate         // session store and revocation check; nil in unit tests without auth
	conds          *conditionsState
	health         *healthMonitor
	booting        atomic.Bool
	allowLinux     atomic.Bool
	hostOSOverride string // test-only override for runtime.GOOS in platform matching

	segs segmentCache // what each bridge's wire said when probed (network_segment.go)

	catalogDir     catalogDirCache // remote catalog directory index (catalog_directory.go)
	catalogCfgMu   sync.Mutex      // serializes configured catalog list edits (settings_handler.go)
	catalogAutoMu  sync.Mutex      // last automatic catalog refresh (catalog_scheduler.go)
	catalogAutoAt  time.Time
	catalogAutoErr string
}

// backendFor returns the runtime a stack runs on. A stack is bound to one
// engine for life; if that engine isn't registered (appjail vanished, fjordd
// moved into a container) the result is engine.Unavailable for THAT engine,
// never a fallback to the default -- bringing an appjail stack up with
// podman-compose would create a second copy of it, and Down/Delete would
// "succeed" without touching the jails. Never nil (see primaryBackend).
func (s *server) backendFor(st *stack.Stack) engine.Backend {
	name := st.EngineName()
	if b, ok := s.backend(name); ok {
		return b
	}
	return engine.Unavailable(name)
}

// backend looks up a registered engine by name.
func (s *server) backend(name string) (engine.Backend, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.backends[name]
	return b, ok
}

// defaultEngine is the engine new installs use unless the wizard picks another.
func (s *server) defaultEngine() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.defEngine
}

// remoteVolumeBackend returns an engine that can mount remote (nfs/smb) folders
// and store SMB credentials -- the default engine when it can, else any that
// can, or nil if none do.
func (s *server) remoteVolumeBackend() engine.Backend {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if be, ok := s.backends[s.defEngine]; ok && be.Capabilities().RemoteVolumes {
		return be
	}
	for _, be := range s.backends {
		if be.Capabilities().RemoteVolumes {
			return be
		}
	}
	return nil
}

// engineCount is how many engines are registered.
func (s *server) engineCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.backends)
}

// setDefaultEngine records the operator's default; the caller has verified
// it's registered.
func (s *server) setDefaultEngine(name string) {
	s.mu.Lock()
	s.defEngine = name
	s.mu.Unlock()
}

// primaryBackend is the default engine's backend -- used for engine-agnostic
// queries (volumes, networks, host port scan) that aren't tied to a stack.
// Never nil (see backendFor).
func (s *server) primaryBackend() engine.Backend {
	if b, ok := s.backend(s.defaultEngine()); ok {
		return b
	}
	return engine.Unavailable("")
}

// rebuildBackends re-derives the engine registry + default from current settings
// (e.g. after enabling/disabling an engine in the Plugins tab), so a toggle takes
// effect without restarting fjordd.
func (s *server) rebuildBackends() {
	backends, def := buildBackends(s.fjordRoot)
	s.mu.Lock()
	s.backends, s.defEngine = backends, def
	s.mu.Unlock()
}

// registerNewEngines picks up an engine installed since fjordd started (from
// the setup page, or by hand), so a fresh host needs no restart. Reports
// whether anything was added. The default in effect is pinned first, so a new
// engine is a new choice, not the new default -- unless there was none.
func (s *server) registerNewEngines() bool {
	disabled := map[string]bool{}
	for _, name := range loadSettings(s.fjordRoot).DisabledEngines {
		disabled[name] = true
	}
	var added []string
	for _, d := range engineDescriptors {
		if _, ok := s.backend(d.Name); ok || disabled[d.Name] {
			continue
		}
		if ok, _, _ := d.Available(); ok {
			added = append(added, d.Name)
		}
	}
	if len(added) == 0 {
		return false
	}
	s.pinDefaultEngine()
	s.rebuildBackends()
	log.Printf("engine: %s now available (default %s)", strings.Join(added, ", "), s.defaultEngine())
	return true
}

// doctorEngines are the engines whose checks the setup page shows: the
// registered ones, or on a host with none yet, the one fjord would use
// (FJORD_ENGINE or Settings, else the first), so a fresh host is told what to
// install instead of seeing nothing to do.
func (s *server) doctorEngines() []string {
	if names := s.engineNames(); len(names) > 0 {
		return names
	}
	for _, want := range []string{os.Getenv("FJORD_ENGINE"), loadSettings(s.fjordRoot).DefaultEngine} {
		if _, ok := descriptor(want); ok {
			return []string{want}
		}
	}
	return []string{engineDescriptors[0].Name}
}

// backendForRequest routes an engine-agnostic query to the right runtime: if
// the request names a stack (?stack=<id>), the resources shown must come from
// THAT stack's engine (an appjail stack sees appjail networks, not podman's).
// With no stack it's the default engine's view (Volumes page, install wizard).
func (s *server) backendForRequest(r *http.Request) engine.Backend {
	if id := r.URL.Query().Get("stack"); id != "" {
		if st, err := s.manager.Get(id); err == nil {
			return s.backendFor(st)
		}
	}
	if name := r.URL.Query().Get("engine"); name != "" {
		if b, ok := s.backend(name); ok {
			return b
		}
	}
	return s.primaryBackend()
}

// namedEngineMissing reports a request that asked for an engine this daemon
// does not have -- disabled in the Plugins tab, or never installed.
//
// backendForRequest falls back to the primary backend, which is right for a
// request that named no engine and wrong for one that did: asking for podman
// and being handed appjail's answer under podman's name is not a fallback, it
// is a wrong answer delivered confidently. Callers that accept ?engine= check
// this first and say so instead.
func (s *server) namedEngineMissing(r *http.Request) string {
	name := r.URL.Query().Get("engine")
	if name == "" || r.URL.Query().Get("stack") != "" {
		return ""
	}
	if _, ok := s.backend(name); ok {
		return ""
	}
	return "the " + name + " engine is not available on this host -- it is not installed, or it is turned off in Settings > Plugins"
}

// routes registers every HTTP handler on mux.
func (s *server) routes(mux *http.ServeMux) {
	mux.HandleFunc("/catalog/", s.handleCatalogFiles)
	mux.HandleFunc("/api/catalog/refresh", s.handleCatalogRefresh)
	mux.HandleFunc("/api/dashboard-icons", s.handleDashboardIcons)
	mux.HandleFunc("/api/registry/versions", s.handleRegistryVersions)
	mux.HandleFunc("/api/registry/rolling", s.handleRegistryRolling)
	mux.HandleFunc("/api/registry/platforms", s.handleRegistryPlatforms)
	mux.HandleFunc("/api/compose/mounts", s.handleComposeMounts)
	mux.HandleFunc("/api/mount-options", s.handleMountOptions)
	mux.HandleFunc("/api/compose/pass-env", s.handleComposePassEnv)
	mux.HandleFunc("/api/ports/free", s.handleFreePorts)
	mux.HandleFunc("/api/settings/storage", s.handleStorageSettings)
	mux.HandleFunc("/api/settings/storage/datasets", s.handleStorageDatasets)
	mux.HandleFunc("/api/settings/storage/datasets/migrate-all", s.handleMigrateAll)
	mux.HandleFunc("/api/settings/storage/datasets/migrate-all/cancel", s.handleMigrateAllCancel)
	mux.HandleFunc("/api/settings/restore-points", s.handleRestorePointSettings)
	mux.HandleFunc("/api/settings/restore-points/run", s.handleRestorePointSettings)
	mux.HandleFunc("/api/notices", s.handleNotices)
	mux.HandleFunc("/api/settings/wizard", s.handleWizardSettings)
	mux.HandleFunc("/api/settings/restart", s.handleRestartSettings)
	mux.HandleFunc("/api/settings/network", s.handleDefaultNetwork)
	mux.HandleFunc("/api/settings/catalog-refresh", s.handleCatalogRefreshSettings)
	mux.HandleFunc("/api/settings/timezone", s.handleTimezoneSettings)
	mux.HandleFunc("/api/settings/linux-containers", s.handleLinuxContainersSettings)
	mux.HandleFunc("/api/settings/self-https", s.handleSelfHTTPS)
	mux.HandleFunc("/api/settings/self-https/require", s.handleSelfHTTPSRequire)
	mux.HandleFunc("/api/settings/self-https/confirm", s.handleSelfHTTPSConfirm)
	mux.HandleFunc("/api/ping", s.handlePing)
	mux.HandleFunc("/api/autoupdate", s.handleAutoUpdate)
	mux.HandleFunc("/api/autoupdate/run", s.handleAutoUpdate)
	mux.HandleFunc("/api/autoupdate/resume", s.handleAutoUpdate)
	mux.HandleFunc("/api/autoupdate/offer", s.handleAutoUpdate)
	mux.HandleFunc("/api/autoupdate/all", s.handleAutoUpdate)
	mux.HandleFunc("/api/setup/state", s.handleSetupState)
	mux.HandleFunc("/api/setup/install", s.handleSetupInstall)
	mux.HandleFunc("/api/system/netavark", s.handleNetavarkSwitchState)
	mux.HandleFunc("/api/system/netavark/switch", s.handleNetavarkSwitch)
	mux.HandleFunc("/api/folder-sets", s.handleFolderSets)
	mux.HandleFunc("/api/plugins", s.handlePlugins)
	mux.HandleFunc("/api/maintenance/status", s.handleMaintenanceStatus)
	mux.HandleFunc("/api/maintenance/df", s.handleDiskUsage)
	mux.HandleFunc("/api/maintenance/prune", s.handlePrune)
	mux.HandleFunc("/api/maintenance/leftovers", s.handleLeftovers)
	mux.HandleFunc("/api/ports", s.handlePorts)
	mux.HandleFunc("/api/networks", s.networksChanged(switchGuard(s.handleNetworks)))
	mux.HandleFunc("/api/networks/suggest", s.handleNetworkSuggest)
	mux.HandleFunc("/api/networks/kinds", s.handleNetworkKinds)
	mux.HandleFunc("/api/networks/parents", s.handleNetworkParents)
	mux.HandleFunc("/api/networks/probe", s.handleNetworkProbe)
	mux.HandleFunc("/api/networks/setup", s.handleNetworkSetup)
	mux.HandleFunc("/api/networks/", s.networksChanged(switchGuard(s.handleNetworkDelete)))
	mux.HandleFunc("/api/volumes", s.handleVolumes)
	mux.HandleFunc("/api/volumes/ensure", s.handleVolumeEnsure)
	mux.HandleFunc("/api/volumes/smb-credentials", s.handleSMBCredentials)
	mux.HandleFunc("/api/volumes/", s.handleVolumeDelete)
	mux.HandleFunc("/api/apps/install", s.handleInstall)
	mux.HandleFunc("/api/apps/size", s.handleInstallSize)
	mux.HandleFunc("/api/apps/", s.handleAppRoutes)
	mux.HandleFunc("/api/adopt", s.handleAdopt)
	mux.HandleFunc("/api/adopt/names", s.handleAdoptable)
	mux.HandleFunc("/api/jails/bases", s.handleJailBases)
	mux.HandleFunc("/api/jails/base-tags", s.handleJailBaseTags)
	mux.HandleFunc("/api/jails/create", s.handleJailCreate)
	mux.HandleFunc("/api/stacks", s.handleStacksList)
	mux.HandleFunc("/api/stacks/reorder", s.handleReorder) // exact match beats the subtree below
	mux.HandleFunc("/api/stacks/", s.handleStackRoutes)
	mux.HandleFunc("/api/updates", s.handleUpdates)
	mux.HandleFunc("/api/history", s.handleHistory)
	mux.HandleFunc("/api/engine", s.handleEngine)
	mux.HandleFunc("/api/engine/install", s.handleEngineInstall)
	mux.HandleFunc("/api/engine/toggle", s.handleEngineToggle)
	mux.HandleFunc("/api/setup", s.handleSetup)
	mux.HandleFunc("/api/host-notices", s.handleHostNotices)
	mux.HandleFunc("/api/host-notices/", s.handleHostNotices)
	mux.HandleFunc("/api/conditions", s.handleConditions)
	mux.HandleFunc("/api/conditions/fix", s.handleConditionsFix)
	mux.HandleFunc("/api/conditions/mute", s.handleConditionsMute)
	mux.HandleFunc("/api/about", s.handleAbout)
	mux.HandleFunc("/api/names", s.handleNames)
	mux.HandleFunc("/api/names/link", s.handleNamesLink)
	mux.HandleFunc("/api/names/self", s.handleNamesSelf)
	mux.HandleFunc("/api/names/", s.handleName)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/jobs", s.handleJobs)
	mux.HandleFunc("/api/jobs/", s.handleJobByID)
	mux.HandleFunc("/api/browse", s.handleBrowse)
	mux.HandleFunc("/api/catalogs", s.handleCatalogs)
	mux.HandleFunc("/api/catalogs/directory", s.handleCatalogDirectory)
	mux.HandleFunc("/api/catalogs/", s.handleCatalogRoutes)
}

// stackWithStatus is the stacks wire format: the on-disk stack plus its live
// container status from the runtime backend.
type stackWithStatus struct {
	*stack.Stack
	Status engine.StackStatus `json:"status"`
	// Busy is what fjord is doing to the stack right now (installing, up,
	// update, restart, down, deleting), or empty. The engine's status alone
	// reads "stopped" for the whole of a pull.
	Busy string `json:"busy,omitempty"`
	// ComposeHash identifies the compose (and director spec) this answer was
	// read from; a save sends it back as baseHash. See composeHash.
	ComposeHash string `json:"composeHash,omitempty"`
	// ComposeError is non-empty when compose.yaml on disk is not valid YAML
	// (e.g. corrupted externally), so the UI does not silently show 0 services.
	ComposeError string `json:"composeError,omitempty"`
	// Services is the stack broken out: what each one runs, the networks and
	// addresses it holds, and what is mounted into it. The fields below
	// describe the STACK's networking, which cannot say which service is on
	// what -- and a project whose app is on the LAN and whose database is on a
	// private segment is exactly the thing worth saying.
	Services []serviceView `json:"services,omitempty"`
	// LinkHost is the address to open this stack at, when one of its services
	// is on a network a browser can reach. Empty means "use this host".
	LinkHost string `json:"linkHost,omitempty"`
	// Network/NetworkIP are read back out of the compose so the Resources tab
	// can show what the stack is actually attached to. Without them its picker
	// defaults to "bridge", which is wrong for every stack on a network.
	Network    string `json:"network,omitempty"`
	NetworkIP  string `json:"networkIp,omitempty"`
	NetworkMAC string `json:"networkMac,omitempty"`
	// Networks is every network the stack is on, in interface order. The
	// three fields above are the first of them, kept for older clients.
	Networks []compose.Attachment `json:"networks,omitempty"`
	// OwnAddress is true when the first network puts the container on a real
	// segment, so the address it holds is somewhere a browser can go. False
	// for a NAT bridge, where the address is private to the host and the
	// stack's published ports are the way in.
	OwnAddress bool `json:"ownAddress,omitempty"`
	// NetworkMode is the built-in choice the stack sits on -- "none" or
	// "host" -- and empty when it is on a named network or the bridge.
	NetworkMode string `json:"networkMode,omitempty"`
	// NoNamedNetworks is set when this stack cannot move onto a named network
	// at all, and NoModes when it cannot take bridge/host/none. Opposite ends
	// of the same picker, and a stack can be at either -- so the UI grays the
	// half that is out of reach instead of letting Save come back 400.
	NoNamedNetworks bool `json:"noNamedNetworks,omitempty"`
	// UnsupportedModes names the built-in choices this stack cannot take, so
	// the picker can leave them out rather than letting Save come back 400.
	// Every engine takes all three today: appjail's host is alias plus
	// ip4/ip6_inherit, set per service by setDirectorModes.
	UnsupportedModes []string `json:"unsupportedModes,omitempty"`
	// StashedNetworks is what the stack was attached to before it was put on
	// a mode. Putting it on one does not throw the addresses away, the same
	// way it does not throw the published ports away.
	StashedNetworks []compose.Attachment `json:"stashedNetworks,omitempty"`
	// Restart is the stack's restart policy, and whether its engine takes one
	// from fjord.
	Restart restartView `json:"restart"`
	// Recovery is what fjord does when a background health check fails.
	Recovery recoveryView `json:"recovery"`
	// LinuxCompat is true when any service in the stack runs a linux/<arch>
	// image on a non-Linux host (e.g. FreeBSD Linuxulator).
	LinuxCompat bool     `json:"linuxCompat,omitempty"`
	GPU         *gpuPlan `json:"gpu,omitempty"`
}

// restartView is a stack's restart policy for the stack page, with what its
// engine offers.
type restartView struct {
	compose.StackRestart
	Policies []string `json:"policies"`
	OnExit   bool     `json:"onExit"`
	// Default: the stack has what a new install on its engine gets.
	Default bool `json:"default"`
}

// buildEnv renders resolved variables into .env lines, sorted for determinism.
// Empty values are skipped -- their compose references were already dropped.
func buildEnv(env map[string]string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		if env[k] == "" {
			continue
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(env[k])
		b.WriteByte('\n')
	}
	return b.String()
}

// streamOutput pipes a command stream to the HTTP response verbatim (ANSI
// escapes intact) -- the log pane parses them itself (ui/src/ansi.ts), so
// colors display and the rest is dropped there, not here.
func streamOutput(w http.ResponseWriter, stream io.ReadCloser) {
	// The backends hand back the read end of an io.Pipe fed by a goroutine.
	// Closing it unblocks that writer if the client vanished mid-stream --
	// without it a follow (logs -f) leaves the goroutine and its podman
	// children parked on a write nobody will ever drain.
	defer stream.Close()
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	buf := make([]byte, 1024)
	for {
		n, err := stream.Read(buf)
		if n > 0 {
			w.Write(buf[:n])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		if err != nil {
			break
		}
	}
}
