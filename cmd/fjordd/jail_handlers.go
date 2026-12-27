package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/registry"
	"github.com/daemonless/fjord/pkg/stack"
)

var (
	jailSlugRe         = regexp.MustCompile(`[^a-z0-9_-]+`)
	validPkgRe         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@+-]*$`)
	validSvcRe         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	validRefRe         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$`)
	validNetRe         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	validPlatRe        = regexp.MustCompile(`^(linux|freebsd)(/[a-z0-9_]+)?$`)
	nativeFreeBSDRelRe = regexp.MustCompile(`^\d+\.\d+-(?:RELEASE|STABLE|CURRENT|RC\d+|BETA\d+|ALPHA\d+)(?:-p\d+)?$`)
	validAllow         = map[string]bool{"allow.mlock": true, "allow.raw_sockets": true, "allow.sysvipc": true, "allow.mount": true, "allow.socket_af": true}
)

func isValidPkg(p string) bool {
	return validPkgRe.MatchString(p) &&
		!strings.Contains(p, "..") &&
		!strings.HasSuffix(p, "-") &&
		!strings.HasSuffix(p, "+")
}

func isValidSvc(s string) bool { return validSvcRe.MatchString(s) && !strings.Contains(s, "..") }

func isValidJailRef(ref string) bool {
	if !validRefRe.MatchString(ref) || strings.Contains(ref, "..") || strings.Contains(ref, ":/") {
		return false
	}
	if strings.HasPrefix(ref, ":") || strings.HasSuffix(ref, ":") ||
		strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, "@") {
		return false
	}
	return true
}

func isNativeFreeBSDReleaseRef(ref string) bool {
	return ref != "" && !strings.ContainsAny(ref, "/:") && nativeFreeBSDRelRe.MatchString(ref)
}

func platformsIncludeOS(plats []string, osName string) bool {
	prefix := strings.ToLower(osName) + "/"
	for _, p := range plats {
		low := strings.ToLower(strings.TrimSpace(p))
		if low == strings.ToLower(osName) || strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

// swallowClosedPipe forwards streaming output to an HTTP PipeWriter while
// ignoring io.ErrClosedPipe if the browser disconnects or refreshes mid-action,
// so long-running creates and package installs always run to completion.
type swallowClosedPipe struct {
	pw *io.PipeWriter
}

func (w swallowClosedPipe) Write(p []byte) (int, error) {
	n, err := w.pw.Write(p)
	if errors.Is(err, io.ErrClosedPipe) {
		return len(p), nil
	}
	return n, err
}

func (s *server) persistentJailBackend(want string) (string, engine.Backend, engine.PersistentJailer, bool) {
	if want != "" {
		if be, ok := s.backend(want); ok {
			if pj, ok := be.(engine.PersistentJailer); ok {
				return want, be, pj, true
			}
		}
		return "", nil, nil, false
	}
	if def := s.defaultEngine(); def != "" {
		if be, ok := s.backend(def); ok {
			if pj, ok := be.(engine.PersistentJailer); ok {
				return def, be, pj, true
			}
		}
	}
	for _, name := range s.engineNames() {
		if be, ok := s.backend(name); ok {
			if pj, ok := be.(engine.PersistentJailer); ok {
				return name, be, pj, true
			}
		}
	}
	return "", nil, nil, false
}

// handleJailBases returns catalog-provided base OCI image repos (filtered to
// the selected engine's supported OSes) plus any native OS releases from the
// engine (e.g. AppJail's fetched FreeBSD releases).
func (s *server) handleJailBases(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	engName, be, pj, ok := s.persistentJailBackend(r.URL.Query().Get("engine"))
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"engine":   "",
			"releases": []engine.JailRelease{},
			"bases":    []catalog.BaseEntry{},
		})
		return
	}

	releases, _ := pj.Releases(r.Context())
	if releases == nil {
		releases = []engine.JailRelease{}
	}

	// Filter catalog bases to OSes this engine can actually run on this host.
	plats := engine.SupportedPlatformsFor(s.effectiveOS(), s.effectiveArch(), be.Capabilities(), s.linuxContainersEnabled())
	allowedOS := map[string]bool{}
	for _, p := range plats {
		if osName, _, ok := strings.Cut(p, "/"); ok {
			allowedOS[osName] = true
		}
	}
	var bases []catalog.BaseEntry
	if s.cat != nil {
		bases = s.cat.Bases(func(osList []string) bool {
			for _, o := range osList {
				if allowedOS[strings.ToLower(o)] {
					return true
				}
			}
			return false
		})
	}
	if bases == nil {
		bases = []catalog.BaseEntry{}
	}
	hostOS := s.effectiveOS()
	slices.SortStableFunc(bases, func(a, b catalog.BaseEntry) int {
		aNative := len(a.OS) == 0 || slices.Contains(a.OS, hostOS)
		bNative := len(b.OS) == 0 || slices.Contains(b.OS, hostOS)
		if aNative != bNative {
			if aNative {
				return -1
			}
			return 1
		}
		return 0
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"engine":        engName,
		"releases":      releases,
		"bases":         bases,
		"linuxDisabled": be.Capabilities().LinuxCompat && hostOS == "freebsd" && !s.linuxContainersEnabled(),
	})
}

// handleJailBaseTags returns a clean, ranked tag list for a cataloged OS base
// image repo, filtering out date-stamped snapshots, arch tags, and pre-releases.
// Only repos present in configured base catalogs are queried so user input
// cannot drive arbitrary outbound registry requests.
func (s *server) handleJailBaseTags(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	want := strings.TrimSpace(r.URL.Query().Get("image"))
	if want == "" {
		http.Error(w, "image query param required", http.StatusBadRequest)
		return
	}
	repo, defaultTag := s.lookupCatalogBaseRepo(want)
	if repo == "" {
		http.Error(w, "unknown base image", http.StatusNotFound)
		return
	}
	preferred := strings.TrimSpace(r.URL.Query().Get("preferred"))
	if preferred == "" {
		preferred = defaultTag
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	raw, err := registry.CachedTags(ctx, repo)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	tags := registry.FilterBaseTags(raw, preferred)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"tags": tags})
}

func (s *server) lookupCatalogBaseRepo(want string) (repo, defaultTag string) {
	if s.cat == nil || want == "" {
		return "", ""
	}
	for _, b := range s.cat.Bases(nil) {
		if b.Repo == want {
			return b.Repo, b.DefaultTag
		}
	}
	return "", ""
}

type createJailRequest struct {
	Name        string            `json:"name"`
	DisplayName string            `json:"displayName,omitempty"`
	Engine      string            `json:"engine,omitempty"`
	Release     string            `json:"release"`
	Type        string            `json:"type,omitempty"` // "thin" | "thick"
	Platform    string            `json:"platform,omitempty"`
	KeepAlive   bool              `json:"keepAlive,omitempty"`
	Network     string            `json:"network,omitempty"`
	IP          string            `json:"ip,omitempty"`
	Allow       []string          `json:"allow,omitempty"`
	Mounts      []string          `json:"mounts,omitempty"`
	Packages    []string          `json:"packages,omitempty"`
	WebPort     int               `json:"webPort,omitempty"`
	Start       *bool             `json:"start,omitempty"`
	Icon        *stackIconRequest `json:"icon,omitempty"`
}

// handleJailCreate creates and starts a persistent jail or container and
// registers it as a first-class jail stack in fjord.
func (s *server) handleJailCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if why := switchBusy(); why != "" {
		http.Error(w, why, http.StatusConflict)
		return
	}
	var req createJailRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	name := strings.Trim(jailSlugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(req.Name)), "-"), "-_")
	if !stack.ValidName(name) {
		http.Error(w, "invalid jail name: start with a letter or digit and use letters, digits, '_' or '-' (max 63); 'reorder' is reserved", http.StatusBadRequest)
		return
	}
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName != "" && !stack.ValidDisplayName(displayName) {
		http.Error(w, "invalid display name: letters, digits, spaces, '.', '_' and '-' only (max 64)", http.StatusBadRequest)
		return
	}

	req.Release = strings.TrimSpace(req.Release)
	if !isValidJailRef(req.Release) {
		http.Error(w, "invalid base image or release", http.StatusBadRequest)
		return
	}
	req.Platform = strings.ToLower(strings.TrimSpace(req.Platform))
	if req.Platform != "" {
		if !validPlatRe.MatchString(req.Platform) {
			http.Error(w, "invalid platform", http.StatusBadRequest)
			return
		}
		if !strings.Contains(req.Platform, "/") {
			req.Platform = req.Platform + "/" + s.effectiveArch()
		}
	}
	req.Network = strings.TrimSpace(req.Network)
	if req.Network != "" && !validNetRe.MatchString(req.Network) {
		http.Error(w, "invalid network name", http.StatusBadRequest)
		return
	}
	req.IP = strings.TrimSpace(req.IP)
	if req.IP != "" {
		if _, _, err := engine.ValidateJailIP(req.IP); err != nil {
			http.Error(w, "invalid IP address: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if req.WebPort < 0 || req.WebPort > 65535 {
		http.Error(w, "invalid web port", http.StatusBadRequest)
		return
	}

	seenAllow := map[string]bool{}
	var cleanAllow []string
	for _, a := range req.Allow {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if !strings.HasPrefix(a, "allow.") {
			a = "allow." + a
		}
		if !validAllow[a] {
			http.Error(w, fmt.Sprintf("unsupported jail option %q", a), http.StatusBadRequest)
			return
		}
		if !seenAllow[a] {
			seenAllow[a] = true
			cleanAllow = append(cleanAllow, a)
		}
	}
	engName, be, pj, ok := s.persistentJailBackend(req.Engine)
	if !ok {
		http.Error(w, "no enabled engine supports persistent jails on this host", http.StatusBadRequest)
		return
	}
	caps := be.Capabilities()
	hostOS := s.effectiveOS()

	var cleanMounts []string
	seenDst := map[string]bool{}
	for _, m := range req.Mounts {
		if strings.TrimSpace(m) == "" {
			continue
		}
		src, dst, ro, selinux, merr := engine.ValidateJailMountWithOptions(m, s.fjordRoot)
		if merr != nil {
			http.Error(w, merr.Error(), http.StatusBadRequest)
			return
		}
		if selinux != "" && (hostOS == "freebsd" || caps.DirectorBundles) {
			http.Error(w, fmt.Sprintf("SELinux mount option :%s is not supported on this host or engine", selinux), http.StatusBadRequest)
			return
		}
		if seenDst[dst] {
			http.Error(w, fmt.Sprintf("duplicate mount destination %q", dst), http.StatusBadRequest)
			return
		}
		seenDst[dst] = true
		cleanMounts = append(cleanMounts, src+":"+dst+engine.FormatJailMountOpt(ro, selinux))
	}
	var cleanPkgs []string
	for _, p := range req.Packages {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !isValidPkg(p) {
			http.Error(w, fmt.Sprintf("invalid package name %q", p), http.StatusBadRequest)
			return
		}
		cleanPkgs = append(cleanPkgs, p)
	}
	req.Allow = cleanAllow
	req.Mounts = cleanMounts

	isNativeRel := isNativeFreeBSDReleaseRef(req.Release)
	if isNativeRel && !caps.NativeReleases {
		http.Error(w, engName+" does not support native FreeBSD base releases", http.StatusBadRequest)
		return
	}

	if hostOS == "freebsd" {
		if strings.HasPrefix(req.Platform, "linux") {
			if !caps.LinuxCompat || !s.linuxContainersEnabled() {
				http.Error(w, "Linux containers are turned off; enable them in Settings -> Extensions", http.StatusConflict)
				return
			}
		} else if req.Platform == "" && !isNativeRel && !strings.Contains(req.Release, "@") {
			pctx, pcancel := context.WithTimeout(r.Context(), 10*time.Second)
			plats, perr := s.platformsOf(pctx, registry.Repo(req.Release), installTag(req.Release))
			pcancel()
			if perr == nil && len(plats) > 0 && !platformsIncludeOS(plats, "freebsd") && platformsIncludeOS(plats, "linux") {
				if !caps.LinuxCompat || !s.linuxContainersEnabled() {
					http.Error(w, req.Release+" is a Linux image and Linux containers are turned off; enable them in Settings -> Extensions", http.StatusConflict)
					return
				}
				req.Platform = "linux/" + s.effectiveArch()
			}
		}
	}

	jailType := req.Type
	if jailType != "thick" {
		jailType = "thin"
	}

	// Acquire the stack lock BEFORE checking manager.Get(name) so concurrent
	// creates for the same slug cannot race and overwrite an existing stack.
	unlock, ok := lockStackAs(name, "installing")
	if !ok {
		http.Error(w, "a stack named "+name+" is busy", http.StatusConflict)
		return
	}
	if _, err := s.manager.Get(name); err == nil {
		unlock()
		http.Error(w, "a stack named "+name+" already exists", http.StatusConflict)
		return
	}

	var cb strings.Builder
	if req.WebPort > 0 {
		fmt.Fprintf(&cb, "x-fjord:\n  web_port: \"%d\"\n", req.WebPort)
	}
	fmt.Fprintf(&cb, "services:\n  %s:\n    image: %q\n    restart: unless-stopped\n",
		name, req.Release)
	if req.Platform != "" {
		fmt.Fprintf(&cb, "    platform: %q\n", req.Platform)
	}
	if len(req.Allow) > 0 {
		cb.WriteString("    annotations:\n")
		for _, a := range req.Allow {
			fmt.Fprintf(&cb, "      org.freebsd.jail.%s: \"true\"\n", a)
		}
	}
	if req.WebPort > 0 && (req.Network == "" || req.Network == "bridge") {
		fmt.Fprintf(&cb, "    ports:\n      - \"%d:%d\"\n", req.WebPort, req.WebPort)
	}
	if len(req.Mounts) > 0 {
		cb.WriteString("    volumes:\n")
		for _, m := range req.Mounts {
			fmt.Fprintf(&cb, "      - %q\n", m)
		}
	}
	composeYAML := cb.String()
	switch req.Network {
	case "", "bridge":
		// default bridge
	case "host":
		m, err := composepkg.HostNetwork(composeYAML)
		if err != nil {
			unlock()
			http.Error(w, "host network: "+err.Error(), http.StatusInternalServerError)
			return
		}
		composeYAML = m
	case "none":
		m, err := composepkg.DisableNetwork(composeYAML)
		if err != nil {
			unlock()
			http.Error(w, "disable network: "+err.Error(), http.StatusInternalServerError)
			return
		}
		composeYAML = m
	default:
		if msg := s.networkUnusable(r.Context(), engName, req.Network); msg != "" {
			unlock()
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		att := composepkg.Attachment{
			Service: name,
			Network: req.Network,
			IP:      req.IP,
		}
		if msg := attachmentsUnusable([]composepkg.Attachment{att}, s.engineNetworks(r.Context(), engName)); msg != "" {
			unlock()
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		inj, err := composepkg.InjectNetworks(composeYAML, []composepkg.Attachment{att})
		if err != nil {
			unlock()
			http.Error(w, "network attach: "+err.Error(), http.StatusInternalServerError)
			return
		}
		composeYAML = inj
	}

	st := &stack.Stack{
		Name:        name,
		DisplayName: displayName,
		Compose:     composeYAML,
	}
	if elevated := elevatedCapabilities(elevatedSpec{Compose: composeYAML}, s.elevatedCapConfig()); len(elevated) > 0 {
		if !s.requireStepUp(w, r) {
			unlock()
			return
		}
	}
	if c := s.conflicts(r.Context(), st, fixInWizard); len(c) > 0 {
		unlock()
		http.Error(w, strings.Join(c, "; "), http.StatusConflict)
		return
	}
	var resolvedIcon *resolvedStackIcon
	if req.Icon != nil {
		var iconErr *stackIconError
		resolvedIcon, iconErr = s.resolveStackIcon(r.Context(), *req.Icon)
		if iconErr != nil {
			unlock()
			http.Error(w, iconErr.msg, iconErr.status)
			return
		}
	}
	if err := s.manager.Save(st); err != nil {
		unlock()
		http.Error(w, "save stack: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if resolvedIcon != nil {
		if _, err := writeStackIcon(st.Dir, resolvedIcon.ext, resolvedIcon.data); err != nil {
			_ = s.manager.Delete(name)
			unlock()
			http.Error(w, "save icon: "+err.Error(), http.StatusInternalServerError)
			return
		}
		st.Icon, st.IconRev = stack.IconInfo(st.Dir)
	}
	if problems := s.provisionBindDirs(st, nil); len(problems) > 0 {
		_ = s.manager.Delete(name)
		unlock()
		http.Error(w, "pre-flight failed:\n  "+strings.Join(problems, "\n  "), http.StatusConflict)
		return
	}
	_ = s.manager.EnsureState(name)
	_ = s.manager.SetEngine(name, engName)
	if displayName != "" {
		_ = s.manager.SetDisplayName(name, displayName)
	}
	wantStart := req.Start == nil || *req.Start
	desiredState := "running"
	if !wantStart {
		desiredState = "stopped"
	}
	_ = s.manager.UpdateState(name, func(state *stack.State) *stack.State {
		if state == nil {
			return nil
		}
		state.PersistentJail = true
		state.UpdatePolicy = "off"
		state.Restart = "unless-stopped"
		state.DesiredState = desiredState
		return state
	})

	spec := engine.PersistentJailSpec{
		Name:      name,
		Release:   req.Release,
		Type:      jailType,
		Platform:  req.Platform,
		KeepAlive: req.KeepAlive,
		Network:   req.Network,
		IP:        req.IP,
		Allow:     req.Allow,
		Mounts:    req.Mounts,
		Packages:  cleanPkgs,
		WebPort:   req.WebPort,
		NoStart:   !wantStart,
	}

	pr, pw := io.Pipe()
	var seen bytes.Buffer
	out := io.MultiWriter(swallowClosedPipe{pw: pw}, outputs.current(name, "installing"), &seen)
	note := newNote(history.Install, triggerOf(r))
	go func() {
		// LIFO: unlock() runs BEFORE pw.Close() so the client never sees EOF
		// while busyOps[name] is still "installing".
		defer pw.Close()
		defer unlock()
		defer s.invalidateDiskUsage(be)
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout())
		defer cancel()
		if err := pj.CreateJail(ctx, spec, out); err != nil {
			if !strings.Contains(seen.String(), "[error]") {
				fmt.Fprintf(out, "[error] %v\n", err)
			}
			s.writeHistory(name, note, true, err.Error())
			// Never destroy a pre-existing unmanaged container or jail on the host.
			if !strings.Contains(err.Error(), "already exists on this host") {
				dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Second)
				_ = pj.DestroyJail(dctx, name, io.Discard)
				dcancel()
			}
			_ = s.manager.Delete(name)
			return
		}
		if wantStart {
			if saved, gerr := s.manager.Get(name); gerr == nil {
				s.keepAddresses(ctx, saved)
			}
		}
		s.writeHistory(name, note, false, "")
	}()

	streamOutput(w, pr)
}

func (s *server) stackJailPackagesGet(w http.ResponseWriter, r *http.Request, name string) {
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if st.State == nil || !st.State.PersistentJail {
		http.Error(w, "not a persistent jail", http.StatusBadRequest)
		return
	}
	pj, ok := s.backendFor(st).(engine.PersistentJailer)
	if !ok {
		http.Error(w, "engine does not support package management", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	pkgs, err := pj.ListPackages(ctx, name)
	if err != nil {
		http.Error(w, "list packages: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if pkgs == nil {
		pkgs = []engine.JailPackage{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"packages": pkgs})
}

func (s *server) stackJailPackagesPost(w http.ResponseWriter, r *http.Request, name string) {
	if !s.requireStepUp(w, r) {
		return
	}
	if why := switchBusy(); why != "" {
		http.Error(w, why, http.StatusConflict)
		return
	}
	var req struct {
		Install []string `json:"install,omitempty"`
		Remove  string   `json:"remove,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if st.State == nil || !st.State.PersistentJail {
		http.Error(w, "not a persistent jail", http.StatusBadRequest)
		return
	}
	pj, ok := s.backendFor(st).(engine.PersistentJailer)
	if !ok {
		http.Error(w, "engine does not support package management", http.StatusBadRequest)
		return
	}
	req.Remove = strings.TrimSpace(req.Remove)
	if req.Remove != "" && !isValidPkg(req.Remove) {
		http.Error(w, "invalid package name", http.StatusBadRequest)
		return
	}
	var clean []string
	for _, p := range req.Install {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !isValidPkg(p) {
			http.Error(w, fmt.Sprintf("invalid package name %q", p), http.StatusBadRequest)
			return
		}
		clean = append(clean, p)
	}
	if req.Remove == "" && len(clean) == 0 {
		http.Error(w, "specify install or remove", http.StatusBadRequest)
		return
	}
	unlock, ok := lockStackAs(name, "updating")
	if !ok {
		http.Error(w, anotherOperation(name), http.StatusConflict)
		return
	}
	pr, pw := io.Pipe()
	out := io.MultiWriter(swallowClosedPipe{pw: pw}, outputs.current(name, "updating"))
	note := newNote(history.Update, triggerOf(r))
	if req.Remove != "" {
		note.detail = "Removed package " + req.Remove
	} else {
		note.detail = "Installed packages: " + strings.Join(clean, ", ")
	}
	go func() {
		defer pw.Close()
		defer unlock()
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout())
		defer cancel()
		var opErr error
		if req.Remove != "" {
			if opErr = pj.RemovePackage(ctx, name, req.Remove, out); opErr != nil {
				fmt.Fprintf(out, "[error] remove %s: %v\n", req.Remove, opErr)
			}
		} else {
			if opErr = pj.InstallPackages(ctx, name, clean, out); opErr != nil {
				fmt.Fprintf(out, "[error] install failed: %v\n", opErr)
			}
		}
		if opErr != nil {
			s.writeHistory(name, note, true, opErr.Error())
		} else {
			s.writeHistory(name, note, false, "")
		}
	}()
	streamOutput(w, pr)
}

func (s *server) stackJailServicesGet(w http.ResponseWriter, r *http.Request, name string) {
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if st.State == nil || !st.State.PersistentJail {
		http.Error(w, "not a persistent jail", http.StatusBadRequest)
		return
	}
	pj, ok := s.backendFor(st).(engine.PersistentJailer)
	if !ok {
		http.Error(w, "engine does not support service management", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	svcs, err := pj.ListServices(ctx, name)
	if err != nil {
		http.Error(w, "list services: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if svcs == nil {
		svcs = []engine.JailService{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"services": svcs})
}

func (s *server) stackJailServicesPost(w http.ResponseWriter, r *http.Request, name string) {
	if !s.requireStepUp(w, r) {
		return
	}
	if why := switchBusy(); why != "" {
		http.Error(w, why, http.StatusConflict)
		return
	}
	var req struct {
		Service string `json:"service"`
		Action  string `json:"action"` // start | stop | restart | enable | disable
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	if !isValidSvc(req.Service) {
		http.Error(w, "invalid service name", http.StatusBadRequest)
		return
	}
	if !slices.Contains([]string{"start", "stop", "restart", "enable", "disable"}, req.Action) {
		http.Error(w, "invalid action", http.StatusBadRequest)
		return
	}
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if st.State == nil || !st.State.PersistentJail {
		http.Error(w, "not a persistent jail", http.StatusBadRequest)
		return
	}
	pj, ok := s.backendFor(st).(engine.PersistentJailer)
	if !ok {
		http.Error(w, "engine does not support service management", http.StatusBadRequest)
		return
	}
	if req.Action == "enable" || req.Action == "disable" {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		defer cancel()
		if err := pj.SetServiceEnabled(ctx, name, req.Service, req.Action == "enable"); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
		return
	}
	unlock, ok := lockStackAs(name, "service")
	if !ok {
		http.Error(w, anotherOperation(name), http.StatusConflict)
		return
	}
	pr, pw := io.Pipe()
	out := io.MultiWriter(swallowClosedPipe{pw: pw}, outputs.current(name, "service"))
	go func() {
		defer pw.Close()
		defer unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := pj.ControlService(ctx, name, req.Service, req.Action, out); err != nil {
			fmt.Fprintf(out, "[error] %s %s: %v\n", req.Action, req.Service, err)
		}
	}()
	streamOutput(w, pr)
}
