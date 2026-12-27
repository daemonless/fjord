package main

import (
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/engine/appjail"
	"github.com/daemonless/fjord/pkg/engine/podman"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
	"github.com/daemonless/fjord/ui"
)

// version identifies this build; overridden at release time via
// `go build -ldflags "-X main.version=X.Y.Z"`. Dev builds carry the next
// version with a -dev suffix so they read as ahead of the last release.
var version = "0.2.2-dev"

// envOr returns the environment variable key, or def when it is unset/empty.
// Used to default a flag to its FJORD_* env var.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// engineDescriptors is the registry of known engines, in default-preference
// order. Adding an engine is adding its Descriptor here -- no engine-specific
// code lives in the generic daemon; each engine describes and detects itself.
var engineDescriptors = enginesFor([]engine.Descriptor{
	podman.Descriptor,
	appjail.Descriptor,
}, runtime.GOOS)

// enginesFor keeps the engines that run on goos.
func enginesFor(all []engine.Descriptor, goos string) []engine.Descriptor {
	var out []engine.Descriptor
	for _, d := range all {
		if d.OS == "" || d.OS == goos {
			out = append(out, d)
		}
	}
	return out
}

// engineNames joins the registered engine names for help text.
func engineNames() string {
	names := make([]string, 0, len(engineDescriptors))
	for _, d := range engineDescriptors {
		names = append(names, d.Name)
	}
	return strings.Join(names, "|")
}

// buildBackends registers every engine that reports itself available on this
// host. All coexist -- each stack routes to its own engine. Returns the
// registry and the default engine for new installs.
func buildBackends(fjordRoot string) (map[string]engine.Backend, string) {
	settings := loadSettings(fjordRoot)
	disabled := map[string]bool{}
	for _, name := range settings.DisabledEngines {
		disabled[name] = true
	}
	backends := map[string]engine.Backend{}
	for _, d := range engineDescriptors {
		ok, reason, warning := d.Available()
		if !ok {
			log.Printf("engine: %s unavailable (%s)", d.Name, reason)
			continue
		}
		if disabled[d.Name] {
			log.Printf("engine: %s available but disabled (Plugins)", d.Name)
			continue
		}
		backends[d.Name] = d.New()
		if warning != "" {
			log.Printf("engine: %s available (%s)", d.Name, warning)
		} else {
			log.Printf("engine: %s available", d.Name)
		}
	}

	// Default: first available engine, then the Settings choice / FJORD_ENGINE
	// if that engine is actually registered.
	def := ""
	for _, d := range engineDescriptors {
		if _, ok := backends[d.Name]; ok {
			def = d.Name
			break
		}
	}
	for _, want := range []string{settings.DefaultEngine, os.Getenv("FJORD_ENGINE")} {
		if _, ok := backends[want]; ok && want != "" {
			def = want
		}
	}
	return backends, def
}

// uiCSP blocks arbitrary inline script execution and javascript: URLs while
// allowing the inline pre-paint theme script in ui/index.html, the Svelte
// bundle, CodeMirror inline styles, WebSockets, name-trust probes, and catalog icons.
const uiCSP = "default-src 'self'; script-src 'self' 'sha256-tgTmSEbYpQj5629RZ4PLdv8iOoP8fH7Bgwv/EI7vOrU='; style-src 'self' 'unsafe-inline'; img-src 'self' data: https: http:; connect-src 'self' ws: wss: https: http:; font-src 'self' data:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'"

// cacheControl keeps the SPA shell out of the browser's cache altogether,
// while letting the content-hashed assets cache forever. The embedded FS
// sends no ETag or Last-Modified (embed files have zero modtime), so a
// cached index.html would point at a bundle no longer present after a
// redeploy. "no-cache" (revalidate) was not enough: Chrome restores a tab
// after a restart without validating, ran the old bundle from before the
// sign-in work, and that bundle's cached "no account" answer put Set up in
// front of someone with an account (netlab, 2026-10-26). "no-store" leaves
// nothing to restore from; the page is a few KB.
func cacheControl(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Security-Policy", uiCSP)
		}
		next.ServeHTTP(w, r)
	})
}

// compressible is the asset types worth gzipping: the bundle is over a
// megabyte of JavaScript and was going out uncompressed, which costs nothing
// on a LAN and a great deal over anything else. Images and fonts are already
// compressed and only get bigger for the trouble.
func compressible(path string) bool {
	switch {
	case strings.HasSuffix(path, ".js"), strings.HasSuffix(path, ".css"),
		strings.HasSuffix(path, ".json"), strings.HasSuffix(path, ".svg"),
		strings.HasSuffix(path, ".html"), path == "/":
		return true
	}
	return false
}

// gzipAssets compresses the UI's own files. Deliberately not applied to the
// API: a streaming endpoint (logs, exec output, install progress) must reach
// the browser as it is written, and a compressor holding bytes back to fill a
// window would stall exactly the things that have to be live.
func gzipAssets(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !compressible(r.URL.Path) || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		// Content-Length no longer describes the body, and the response now
		// varies by request header -- a cache that missed either would serve
		// gzip to a client that cannot read it.
		w.Header().Del("Content-Length")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		gz := gzip.NewWriter(w)
		defer gz.Close()
		next.ServeHTTP(gzipWriter{ResponseWriter: w, w: gz}, r)
	})
}

// gzipWriter sends the body through the compressor while leaving headers and
// the status line on the real ResponseWriter.
type gzipWriter struct {
	http.ResponseWriter
	w *gzip.Writer
}

func (g gzipWriter) Write(b []byte) (int, error) { return g.w.Write(b) }

const defaultStacksDir = "/var/db/fjord/stacks"

func main() {
	// Config comes from FJORD_* env vars; each is also a flag that overrides
	// its env var. Flags default to the env value (or the built-in default),
	// and the resolved value is written back to the env so every consumer --
	// some deep in the engine packages -- reads one source of truth.
	if len(os.Args) > 1 && os.Args[1] == "passwd" {
		if err := runPasswd(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			if !errors.Is(err, flag.ErrHelp) {
				fmt.Fprintf(os.Stderr, "fjordd passwd: %v\n", err)
			}
			os.Exit(1)
		}
		return
	}
	if isCLIInvocation(os.Args) {
		os.Exit(runCLI(os.Args, os.Stdin, os.Stdout, os.Stderr))
	}
	var (
		fVersion      = flag.Bool("version", false, "print version and exit")
		fVersionV     = flag.Bool("v", false, "print version and exit (alias)")
		fListen       = flag.String("listen", envOr("FJORD_LISTEN", ":3567"), "listen address")
		fStacksDir    = flag.String("stacks-dir", envOr("FJORD_STACKS_DIR", defaultStacksDir), "stacks directory")
		fStorageBase  = flag.String("storage-base", os.Getenv("FJORD_STORAGE_BASE"), "default App data location")
		fEngine       = flag.String("engine", os.Getenv("FJORD_ENGINE"), "default engine ("+engineNames()+")")
		fPodmanSocket = flag.String("podman-socket", os.Getenv("FJORD_PODMAN_SOCKET"), "podman API socket")
		fHostAddr     = flag.String("host-addr", os.Getenv("FJORD_HOST_ADDR"), "host address advertised to the UI")
		fCatalogURL   = flag.String("catalog-url", os.Getenv("FJORD_CATALOG_URL"), "bootstrap catalog on first run")
		fAllowedHosts = flag.String("allowed-hosts", os.Getenv("FJORD_ALLOWED_HOSTS"), "more names this host answers to, comma-separated (a reverse proxy's)")
		fAuth         = flag.String("auth", os.Getenv("FJORD_AUTH"), "sign-in: password (default), or none when only loopback or --trusted-proxy can connect")
		fTrustedProxy = flag.String("trusted-proxy", os.Getenv("FJORD_TRUSTED_PROXY"), "reverse proxy addresses or ranges, comma-separated (their X-Forwarded-For is believed)")
	)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "fjordd %s\n\nUsage: fjordd [flags]\n       fjordd passwd [--user NAME] [--password-stdin]\n       fjordd <command> [args]   (see `fjordd help`)\n\n"+
			"Each flag can also be set with its FJORD_* env var; the flag wins.\n\nFlags:\n", version)
		flag.PrintDefaults()
	}
	flag.Parse()
	if *fVersion || *fVersionV {
		fmt.Printf("fjordd %s\n", version)
		return
	}
	// Write the resolved config back to the env so all consumers (including
	// engine packages that read os.Getenv directly) honor flag overrides.
	os.Setenv("FJORD_LISTEN", *fListen)
	os.Setenv("FJORD_STACKS_DIR", *fStacksDir)
	os.Setenv("FJORD_LISTEN", *fListen) // the doctor checks the firewall lets this port in
	os.Setenv("FJORD_STORAGE_BASE", *fStorageBase)
	os.Setenv("FJORD_ENGINE", *fEngine)
	os.Setenv("FJORD_PODMAN_SOCKET", *fPodmanSocket)
	os.Setenv("FJORD_HOST_ADDR", *fHostAddr)
	os.Setenv("FJORD_CATALOG_URL", *fCatalogURL)
	os.Setenv("FJORD_ALLOWED_HOSTS", *fAllowedHosts)
	os.Setenv("FJORD_AUTH", *fAuth)
	os.Setenv("FJORD_TRUSTED_PROXY", *fTrustedProxy)

	fmt.Printf("Starting fjordd %s - Compose Manager MVP\n", version)

	stacksDir := os.Getenv("FJORD_STACKS_DIR")
	if stacksDir == "" {
		stacksDir = defaultStacksDir
	}
	// The fjord root (parent of stacks) is where provisioned volumes live.
	fjordRoot := filepath.Dir(stacksDir)
	// Create the data root on startup so a fresh host works without the
	// operator pre-mkdir'ing it (the System check used to just tell them to).
	if err := os.MkdirAll(stacksDir, 0o755); err != nil {
		log.Printf("could not create data root %s: %v (create it and make it writable)", stacksDir, err)
	}
	// Before anything reads or rewrites state: a new version pins addresses
	// into composes at start and migrates settings on load.
	if dst, err := snapshotOnUpgrade(fjordRoot, version, time.Now()); err != nil {
		log.Printf("upgrade to %s: could not save fjord's state first: %v -- tried again at the next start", version, err)
	} else if dst != "" {
		log.Print(snapshotNote(dst, version))
	}

	// App-store catalogs: multiple named sources, fetched and cached locally
	// so the store updates without rebuilding the binary. Sources come from
	// the Settings page (settings.json in the fjord root); FJORD_CATALOG_URL
	// only bootstraps a first entry on a fresh install. Any source added but
	// never fetched (e.g. added while offline) is fetched in the background
	// at startup.
	instanceID = ensureInstance(fjordRoot).ID
	settings := loadSettings(fjordRoot)
	sources := settings.Catalogs
	defaults := defaultCatalogs(runtime.GOOS)
	if env := os.Getenv("FJORD_CATALOG_URL"); env != "" && len(sources) == 0 && !settings.CatalogBootstrapped {
		// FJORD_CATALOG_URL replaces the defaults on a fresh install.
		sources = []catalog.Source{{ID: "default", Name: "default", URL: env}}
		var ids []string
		for _, d := range defaults {
			ids = append(ids, d.ID)
		}
		if err := updateSettings(fjordRoot, func(st *savedSettings) { st.Catalogs, st.CatalogDefaults = sources, ids }); err != nil {
			log.Printf("catalog: could not persist default source: %v", err)
		}
		settings.CatalogDefaults = ids
	}
	// Fresh install: the app store should not be empty out of the box. The
	// defaults are ordinary, removable sources, each added once (see
	// CatalogDefaults), so one deleted later doesn't come back on restart.
	if added, given := newDefaults(sources, settings.CatalogDefaults, settings.CatalogBootstrapped, defaults); len(added) != len(sources) || !slices.Equal(given, settings.CatalogDefaults) {
		sources = added
		if err := updateSettings(fjordRoot, func(st *savedSettings) { st.Catalogs, st.CatalogDefaults = sources, given }); err != nil {
			log.Printf("catalog: could not persist default sources: %v", err)
		}
	}
	// Once any catalog has ever been configured -- bootstrapped here or added
	// by hand -- an empty list later means "removed on purpose", never "fresh".
	if !settings.CatalogBootstrapped && len(sources) > 0 {
		if err := updateSettings(fjordRoot, func(st *savedSettings) { st.CatalogBootstrapped = true }); err != nil {
			log.Printf("catalog: could not persist bootstrap flag: %v", err)
		}
	}
	cat := catalog.New(filepath.Join(fjordRoot, "catalog"), sources)
	if unfetched := cat.Unfetched(); len(unfetched) > 0 {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			for _, src := range unfetched {
				if err := cat.RefreshOne(ctx, src.ID); err != nil {
					log.Printf("catalog %s: initial fetch from %s: %v", src.Name, src.URL, err)
				} else {
					log.Printf("catalog %s: fetched from %s", src.Name, src.URL)
				}
			}
		}()
	}

	// Listen address is resolved before server construction so /api/about can
	// report it. Overridable via FJORD_LISTEN (e.g. "127.0.0.1:3567").
	addr := os.Getenv("FJORD_LISTEN")
	if addr == "" {
		addr = ":3567"
	}

	gate, err := newAuthGate(fjordRoot, addr, authEnv(), os.Getenv("FJORD_TRUSTED_PROXY"))
	if err != nil {
		log.Fatal(err)
	}
	gate.logAuthStart()

	podman.SMBCredDir = filepath.Join(fjordRoot, "smb") // Linux cifs credential files (root-only)
	backends, defEngine := buildBackends(fjordRoot)
	if len(backends) == 0 {
		// Keep serving: the System page reports what's missing and how to fix
		// it. Stack operations fail with engine.ErrUnavailable until restart.
		log.Printf("engine: NO ENGINE AVAILABLE -- stacks can't be managed until one is installed and fjordd restarts")
	}
	manager := stack.NewManager(stacksDir)
	// One-time data migration: stacks written by fjord <= 0.1.1 recorded no
	// engine because podman was the only one. Record it, so nothing at
	// runtime has to guess.
	if migrated, err := manager.MigrateEngine("podman"); err != nil {
		log.Printf("stack migration: %v", err)
	} else if len(migrated) > 0 {
		log.Printf("stack migration: recorded engine podman on %s", strings.Join(migrated, ", "))
	}
	backfillStackIcons(manager, cat)
	backfillStackBanners(manager)
	srv := &server{
		manager:    manager,
		backends:   backends,
		defEngine:  defEngine,
		cat:        cat,
		fjordRoot:  fjordRoot,
		hist:       history.New(fjordRoot),
		stacksDir:  stacksDir,
		listenAddr: addr,
		events:     newEventHub(),
		seen:       newFirstSeen(fjordRoot),
		auto:       newAutoState(fjordRoot),
		rpSched:    newRPScheduleState(fjordRoot),
		live:       newLiveStatus(),
		auth:       gate,
		conds:      newConditionsState(),
		health:     newHealthMonitor(),
	}
	srv.allowLinux.Store(settings.AllowLinuxContainers)
	cat.RunsOn = srv.catalogRunsOn
	if settings.AllowLinuxContainers {
		srv.ensureLinuxBasesCatalog()
	} else {
		srv.setForeignLinuxCatalogsDisabled(true)
	}
	gate.store.onRevoke = func(ids []string) {
		closeShellsForSessions(ids)
		srv.events.closeSessions(ids)
	}
	busyEvents = srv.events
	busyStatusPush = srv.publishStackSnapshot
	srv.jobs = newJobHub(srv.events)
	srv.segs.load(filepath.Join(fjordRoot, "segments.json"))
	go srv.runWireChecks()
	go srv.runConditionsLoop()
	// One server-side loop pushes stack state-changes to all SSE clients.
	go srv.runEventLoop()

	// Serve the embedded UI at /, API + catalog routes beside it.
	distFS, err := fs.Sub(ui.Files, "dist")
	if err != nil {
		log.Fatalf("Failed to sub-directory embedded dist: %v", err)
	}
	http.Handle("/", gzipAssets(cacheControl(http.FileServer(http.FS(distFS)))))
	// Top-level liveness probe (root, not under /api/), unauthenticated so
	// reverse proxies and healthchecks can reach it.
	http.HandleFunc("/healthz", srv.handleHealthz)
	api := http.NewServeMux()
	srv.routes(api)
	gate.routes(api)
	http.Handle("/api/", guardMutationsWith(srv.overTLS, api)) // same-origin + JSON on every mutation
	http.Handle("/catalog/", api)

	// Startup diagnostics in the background (the socket probe can block a few
	// seconds); logs every failed readiness check with its fix.
	go logDoctor(fjordRoot, srv.engineNames())

	// Restore stacks the operator left running before this restart. Runs in
	// the background so the UI comes up immediately; each stack is brought up
	// serially to avoid hammering the runtime.
	if err := srv.ensureFreeBSDGPUCDI(detectGPUFn(), "podman"); err != nil {
		log.Printf("gpu cdi sync at startup: %v", err)
	}
	useNetavarkSettle(srv)
	go startOnBoot(srv)

	// Keep the app store's versions current (interval in Settings → Catalogs).
	go runCatalogScheduler(srv)
	go runFleetScheduler(srv)
	go runKeptDataSweep(srv)
	go runAutoUpdateScheduler(srv)
	go runKeptCopySweep(srv)
	go runDailyRestorePoints(srv)
	startPersistentShellReaper()

	// Default binds all interfaces so container port publishing reaches it; a
	// host daemon can narrow it to loopback via FJORD_LISTEN.
	stopOnSignal()
	fmt.Printf("Web UI listening on %s\n", addr)
	hostname, _ := os.Hostname()
	resolv, _ := os.ReadFile("/etc/resolv.conf")
	srv.hostAllow = newDynamicHostAllow(newHostAllow(hostname, string(resolv), *fAllowedHosts))
	srv.initSelfHTTPS()
	handler := guardHost(srv.hostAllow, srv.requireHTTPS(gate.wrap(http.DefaultServeMux)))
	go serveLocalSocket(filepath.Join(fjordRoot, "fjordd.sock"), handler)
	httpd := &http.Server{
		Addr:    addr,
		Handler: handler,
		// A client that opens connections and never finishes its headers
		// holds them forever otherwise. No read or write timeout: the event
		// stream, logs, action output and the shell stay open for as long
		// as they are watched (a read deadline would survive into the
		// shell's hijacked connection).
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	registerHTTPServer(httpd)
	if err := httpd.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// serveLocalSocket listens on a root-only Unix domain socket at sockPath so
// the local `fjord` CLI can drive the same HTTP/WebSocket handlers without a
// browser session cookie.
func serveLocalSocket(sockPath string, handler http.Handler) {
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		log.Printf("local socket %s: %v", sockPath, err)
		return
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		log.Printf("local socket chmod %s: %v", sockPath, err)
		ln.Close()
		return
	}
	srv := &http.Server{
		Handler:           handler,
		ConnContext:       func(ctx context.Context, _ net.Conn) context.Context { return withLocalSocket(ctx) },
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	registerHTTPServer(srv)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("local socket %s: %v", sockPath, err)
	}
}

// logKept logs what start-on-boot pinned, and what it would not pin.
func logKept(name string, kept, skipped []string) {
	for _, k := range kept {
		log.Printf("start-on-boot: %s: %s", name, k)
	}
	for _, k := range skipped {
		log.Printf("start-on-boot: %s: NOT pinned, the address is taken: %s", name, k)
	}
}

// bootSettleLimit bounds the wait for an engine's own boot start. appjail's
// takes a couple of minutes on a small host; past the limit start on boot goes on
// as before rather than leave every stack down behind a start that hung.
var bootSettleLimit = 10 * time.Minute

// settleBoot waits, once per engine, for an engine that starts stacks itself
// at boot (engine.BootSettler) to finish before the first of its stacks is
// judged. Without it a stack the engine was still starting read as down, and
// bringing it up lost to the engine's own start: appjail answered "has been
// locked", exit 73, and every stack it reached showed a failed start on boot
// though its jail came up.
func settleBoot(settled map[string]bool, engineName string, be engine.Backend) {
	bs, ok := be.(engine.BootSettler)
	if !ok || settled[engineName] {
		return
	}
	settled[engineName] = true
	ctx, cancel := context.WithTimeout(context.Background(), bootSettleLimit)
	defer cancel()
	start := time.Now()
	if err := bs.BootSettle(ctx); err != nil {
		log.Printf("start-on-boot: %s: still starting its own stacks after %s, going on: %v",
			engineName, time.Since(start).Round(time.Second), err)
		return
	}
	if waited := time.Since(start); waited >= time.Second {
		log.Printf("start-on-boot: %s: waited %s for its own boot start", engineName, waited.Round(time.Second))
	}
}

func isBootSettler(be engine.Backend) bool {
	_, ok := be.(engine.BootSettler)
	return ok
}

// boolOrder sorts false before true.
func boolOrder(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// startOnBoot brings up every stack whose recorded desired_state is "running",
// one at a time, so running stacks survive a fjordd or host restart.
// finishDelete completes a delete that a fjordd restart cut short. Its app
// data is kept: whether the delete was to take it is not recorded, and data
// left behind can still be removed by hand where data removed cannot come back.
func finishDelete(srv *server, name string) {
	unlock, ok := lockStackAs(name, "deleting")
	if !ok {
		return
	}
	defer unlock()
	if code, msg := srv.removeStack(name, false, history.ByBoot); code != 0 {
		log.Printf("start-on-boot: %s: finishing its delete: %s", name, msg)
		return
	}
	log.Printf("start-on-boot: %s: finished a delete that a restart cut short (its app data, if any, is kept)", name)
}

func startOnBoot(srv *server) {
	began := time.Now()
	srv.booting.Store(true)
	defer srv.booting.Store(false)
	stacks, err := srv.manager.List()
	if err != nil {
		log.Printf("start-on-boot: list stacks: %v", err)
		return
	}
	booted := hostBooted()
	// Engines that start stacks themselves at boot go last, so waiting on
	// theirs (settleBoot) does not hold up everyone else's.
	slices.SortStableFunc(stacks, func(a, b *stack.Stack) int {
		return boolOrder(isBootSettler(srv.backendFor(a)), isBootSettler(srv.backendFor(b)))
	})
	settled := map[string]bool{}
	var later []*stack.Stack // no DHCP answer yet: tried again below
	for _, s := range stacks {
		// Before any action on the stack, a delete included: each one races
		// the engine's own boot start the same way. Not only at a host boot --
		// a fjordd restarted while it runs meets the same race, and when
		// nothing is starting the check costs one pgrep.
		settleBoot(settled, s.EngineName(), srv.backendFor(s))
		if s.State != nil && s.State.PendingDatasetOp != nil {
			reconcilePendingDatasetOp(srv, s.Name)
		}
		if s.State != nil && s.State.DesiredState == desiredDeleting {
			finishDelete(srv, s.Name)
			continue
		}
		if s.State == nil || (s.State.DesiredState != "running" && s.State.DesiredState != "stopped") {
			continue
		}
		full, err := srv.manager.Get(s.Name)
		if err != nil {
			log.Printf("start-on-boot: load %s: %v", s.Name, err)
			continue
		}
		// A stack with no policy keeps the old rule: up when it was running.
		restarts := srv.bootRestarts(full)
		if !bootStart(s.State.DesiredState, restarts, booted) {
			if booted && s.State.DesiredState == "running" {
				// Left down by its policy (Don't restart), not broken: say it
				// is stopped, or the page reads it as a stack that failed.
				log.Printf("start-on-boot: %s: not started, its restart policy is no", s.Name)
				srv.manager.SetDesiredState(s.Name, "stopped")
			}
			continue
		}
		if s.State.DesiredState == "stopped" {
			// restart: always comes back at a host boot even after a Stop.
			log.Printf("start-on-boot: %s: stopped, but its restart policy is always", s.Name)
			srv.manager.UpdateState(s.Name, func(st *stack.State) *stack.State {
				if st != nil {
					st.DesiredState = "running"
				}
				return st
			})
		}
		// Long enough for a pull: two minutes cut immich's install off
		// mid-pull and left it half made (netlab, 2026-10-04).
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		// A fjordd restart is not a host boot: a stack that is already running
		// must be left alone. `podman-compose up` recreates its containers when
		// the compose file has changed (killing open shells and restarting the
		// app), so only bring up what is actually down.
		if st, err := srv.backendFor(full).Status(ctx, full); err == nil && st.State == "running" {
			if s.State.LastFailure != nil && s.State.LastFailure.Action == "start on boot" {
				srv.manager.UpdateState(s.Name, func(st *stack.State) *stack.State {
					if st != nil {
						st.LastFailure = nil
					}
					return st
				})
			}
			// Pin what it holds before a reboot can hand it out again --
			// stacks from before fjord pinned on start have never had it.
			kept, skipped := srv.keepAddresses(ctx, full)
			logKept(s.Name, kept, skipped)
			cancel()
			continue
		}
		cancel()
		if bootBringUp(srv, full, booted, began) {
			later = append(later, full)
		}
	}
	retryNoDHCP(srv, later, began)
}

// bootDHCPWaits are the pauses between tries of a stack whose network did
// not answer DHCP at a host boot: about five minutes, plus each try's own
// wait for an answer (about 23 s on FreeBSD's epair plugin). Right after a
// boot the network can still be coming up (saturn, 2026-11-27: no answer at
// 22 and 44 s, an address at three minutes); a stack given up on then stays
// down until someone presses Start.
var bootDHCPWaits = []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second, 60 * time.Second, 60 * time.Second, 60 * time.Second}

// noDHCPAnswer is the engine's message for a service that got no address.
func noDHCPAnswer(msg string) bool { return strings.Contains(msg, "no DHCP server answered") }

// retryNoDHCP tries again, after each wait, the stacks whose network gave
// them no address at boot. The last try records its outcome as any boot
// start does; the ones before only log, so the page does not blame the
// network for a boot that has not settled.
func retryNoDHCP(srv *server, later []*stack.Stack, began time.Time) {
	for i, wait := range bootDHCPWaits {
		if len(later) == 0 {
			return
		}
		names := make([]string, len(later))
		for j, s := range later {
			names[j] = s.Name
		}
		log.Printf("start-on-boot: no DHCP answer yet for %s, trying again in %s", strings.Join(names, ", "), wait)
		time.Sleep(wait)
		last := i == len(bootDHCPWaits)-1
		var still []*stack.Stack
		for _, s := range later {
			if bootBringUp(srv, s, !last, began) {
				still = append(still, s)
			}
		}
		later = still
	}
}

// bootBringUp brings one stack up at boot. With retry set, a try that got no
// DHCP answer is not recorded: it returns true and the caller tries again.
// began is when the boot start did, for how long it was tried.
func bootBringUp(srv *server, full *stack.Stack, retry bool, began time.Time) (again bool) {
	name := full.Name
	// Long enough for a pull: two minutes cut immich's install off
	// mid-pull and left it half made (netlab, 2026-10-04).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	// Held like any action: the page shows it starting, and a Start
	// pressed meanwhile is refused instead of racing this one.
	unlock, ok := lockStackAs(name, "up")
	if !ok {
		return false // something else is already acting on it
	}
	if chose := srv.chooseAddresses(ctx, full); chose != "" {
		log.Printf("start-on-boot: %s: %s", name, strings.TrimSpace(chose))
	}
	note := newNote(history.Start, history.ByBoot)
	stream, err := srv.backendFor(full).Up(ctx, full)
	if err != nil {
		log.Printf("start-on-boot: up %s: %v", name, err)
		srv.writeHistory(name, note, true, err.Error())
		unlock()
		return false
	}
	// Judged like any action: an [error] becomes the stack's failure
	// banner. It used to be thrown away and "brought up" logged anyway --
	// for a stack with nothing running (immich, 2026-10-05).
	watch := &errorWatch{}
	kept := outputs.current(name, "start on boot")
	io.Copy(io.MultiWriter(watch, kept), stream) // wait before the next
	stream.Close()
	kept.finish()
	if retry && watch.seen && noDHCPAnswer(watch.Message()) {
		unlock()
		return true
	}
	msg := watch.Message()
	if watch.seen && noDHCPAnswer(msg) && !retry && len(bootDHCPWaits) > 0 {
		n, unit := max(1, int(time.Since(began).Round(time.Minute).Minutes())), "minutes"
		if n == 1 {
			unit = "minute"
		}
		msg = fmt.Sprintf("Tried for %d %s after the host started: %s", n, unit, msg)
	}
	srv.settleOutcome(name, "start on boot", note, watch.seen, msg)
	unlock()
	keptAddrs, skipped := srv.keepAddresses(ctx, full)
	logKept(name, keptAddrs, skipped)
	state := "unknown"
	if st, err := srv.backendFor(full).Status(ctx, full); err == nil {
		state = st.State
	}
	switch {
	case watch.seen:
		log.Printf("start-on-boot: %s did not come up: %s", name, msg)
	case ctx.Err() != nil:
		log.Printf("start-on-boot: %s: gave up after 10m (now %s)", name, state)
	case state != "running":
		log.Printf("start-on-boot: %s is %s after its bring-up", name, state)
	default:
		log.Printf("start-on-boot: brought up %s", name)
	}
	return false
}
