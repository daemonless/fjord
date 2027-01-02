package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
	"github.com/daemonless/fjord/pkg/updates"
)

// storageBase is the default "App data" folder: every app gets
// "<base>/<slug>/<name>". It's the first configured location (Settings), else
// FJORD_STORAGE_BASE, else <fjordRoot>/containers. Older installs that never
// set it kept data under <fjordRoot>/volumes; stacks record absolute paths, so
// nothing moves.
func (s *server) storageBase() string {
	if l := loadSettings(s.fjordRoot).AppData; len(l) > 0 {
		return l[0]
	}
	if b := os.Getenv("FJORD_STORAGE_BASE"); b != "" {
		return b
	}
	return filepath.Join(s.fjordRoot, "containers")
}

// appDataLocations is the ordered list of App data folders an install may
// choose from; the first is the default. One entry when nothing is configured.
func (s *server) appDataLocations() []string {
	if l := loadSettings(s.fjordRoot).AppData; len(l) > 0 {
		return l
	}
	return []string{s.storageBase()}
}

// chooseAppData returns the requested App data folder if it's one of the
// configured locations, else the default (first). The wizard can't point an
// install at an arbitrary path through this field.
func chooseAppData(requested string, locations []string) string {
	requested = strings.TrimSpace(requested)
	for _, l := range locations {
		if requested != "" && requested == l {
			return l
		}
	}
	return locations[0]
}

// storageSlug is a name slugged, the id as fallback (see stack.Slug); a new
// stack's App data folder is its id.
func storageSlug(name, id string) string { return stack.Slug(name, id) }

// installRequest is the /api/apps/install payload: a catalog manifest plus the
// wizard's variable values and an optional macvlan attachment.
// attachments is the request's networks in list form: the multi-network field
// when it is set, else the single Network/IP/MAC triple. One shape reaches the
// injector, so an older client that only knows the triple still works.
func (r installRequest) attachments() []composepkg.Attachment {
	if len(r.Networks) > 0 {
		return r.Networks
	}
	if r.Network == "" || composepkg.BuiltIn(r.Network) {
		return nil
	}
	return []composepkg.Attachment{{Network: r.Network, IP: r.IP, MAC: r.MAC}}
}

// What an install request asks for on the network.
const (
	netActionNothing = ""
	netActionNone    = "none"
	netActionHost    = "host"
	netActionAttach  = "attach"
)

// networkAction decides which of the three a request means.
//
// A per-service list is the whole answer and outranks the stack-wide
// Network/IP/MAC fields, which are the single-network form. The wizard sends
// its chosen network alongside the per-service rows, and that choice can be a
// built-in: read in the other order, HostNetwork() put every service on the
// host's stack, discarded the whole plan, and reported success -- which is
// what "per service didn't save" was.
func (r installRequest) networkAction() string {
	if len(r.Networks) > 0 {
		return netActionAttach
	}
	switch r.Network {
	case composepkg.None:
		return netActionNone
	case composepkg.Host:
		return netActionHost
	}
	// Modes with no interfaces at all is a real answer -- it is what the
	// wizard sends for a stack kept on the arrangement it ships with -- and
	// falling through left SetServiceModes unreached, so the choice was
	// silently dropped for any app not already in that mode.
	if len(r.attachments()) > 0 || len(r.NetworkModes) > 0 {
		return netActionAttach
	}
	return netActionNothing
}

// requestOrigin is the address the browser reached fjord at: scheme from
// the connection (or the proxy in front), host as sent.
func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	if r.Host == "" {
		return ""
	}
	return scheme + "://" + r.Host
}

// seedHostPort stashes webPort as what the one host-networked service of a
// stack publishes once it is off the host's network. Several host-networked
// services would all claim the same port, so those are left alone.
func seedHostPort(composeYAML, webPort string, env map[string]string) (string, error) {
	if webPort == "" {
		return composeYAML, nil
	}
	var hosted []string
	for _, svc := range composepkg.ParseServices(composeYAML, env) {
		if svc.NetworkHost {
			hosted = append(hosted, svc.Name)
		}
	}
	if len(hosted) != 1 {
		return composeYAML, nil
	}
	return composepkg.SeedPublished(composeYAML, hosted[0], webPort)
}

// installNetworkPlan is the service -> spec map this install should apply, or
// nil when the request already answered per service.
//
// The manifest's own declaration is the default, which is what makes a
// one-click install land correctly. But a request carrying a per-service
// interface list has ALREADY had it applied -- the wizard resolved it on
// screen and the operator then edited it -- and re-applying it here threw
// those rows away: immich-server's spec is "default", which matches only a
// stack-wide network, so the service people open ended up on no network at
// all while the rest of the stack moved to the private segment.
func installNetworkPlan(req installRequest, declared map[string]string) map[string]string {
	if len(req.Networks) > 0 || len(req.NetworkModes) > 0 {
		return nil
	}
	if req.NetworkPlan != nil {
		return req.NetworkPlan
	}
	return declared
}

type installRequest struct {
	Name     string            `json:"name"`
	AppID    string            `json:"app_id,omitempty"`  // catalog app id, for icon/link resolution
	Catalog  string            `json:"catalog,omitempty"` // the catalog source it came from
	Manifest string            `json:"manifest"`          // full x-fjord manifest YAML
	Values   map[string]string `json:"values"`
	// Paths carries the wizard's folder list per host-path variable. One entry
	// is the plain value; several become extra binds under the app's own mount
	// point (see applyPathLists). Values still wins when Paths is absent.
	Paths   map[string][]string `json:"paths,omitempty"`
	AppData string              `json:"appData,omitempty"` // chosen App data folder; must be a configured location
	Tag     string              `json:"tag,omitempty"`     // image tag/variant to deploy
	Engine  string              `json:"engine,omitempty"`  // runtime to install on; "" = default
	Network string              `json:"network,omitempty"`
	IP      string              `json:"ip,omitempty"`
	MAC     string              `json:"mac,omitempty"` // pin a MAC so a DHCP reservation resolves
	// Networks is the full list when a stack takes more than one interface.
	// Network/IP/MAC above remain the single-network form.
	Networks []composepkg.Attachment `json:"networks,omitempty"`
	// NetworkPlan overrides the app's own service -> network-spec map, so the
	// wizard can show what the app suggests and let it be changed before
	// install. The specs are resolved here, not there: "private" names a
	// segment that does not exist until this install makes it.
	NetworkPlan map[string]string `json:"networkPlan,omitempty"`
	// NetworkModes is service -> built-in (host/bridge/none). A mode is set on
	// the service rather than joined, so it cannot travel as an attachment.
	NetworkModes map[string]string `json:"networkModes,omitempty"`
	// Choices answers the manifest's choices (choice id -> option id); a
	// choice left out takes its default, so an older client answers nothing
	// and gets the compose as it stands.
	Choices map[string]string `json:"choices,omitempty"`
	// GivenName is the name to give the app once it runs (radarr, for
	// radarr.apps.lan), "" for none. The daemon gives it, after the
	// stay-up check, and says so in the install's Output.
	GivenName string `json:"givenName,omitempty"`
	// Restart is the stack's restart policy; nil takes the Settings default.
	Restart *composepkg.Restart `json:"restart,omitempty"`
	// KeepUpToDate is the wizard's "Keep up to date": true installs its
	// rebuilds and new minor versions by itself (policy minor), false is
	// off, said; nil (an older client, a script) leaves it unset.
	KeepUpToDate *bool `json:"keepUpToDate,omitempty"`
	// FreshData starts over when an earlier install left data where this
	// one puts its own: that data is set aside, not used and not deleted.
	FreshData bool `json:"freshData,omitempty"`
	// Start brings the stack up after creating it. Nil or true starts it
	// immediately; false saves the stack stopped so the user can edit
	// compose.yaml or .env before the first start.
	Start *bool `json:"start,omitempty"`
	// GPU enables host DRM render-node passthrough for apps declaring x-fjord.hardware.gpu.
	GPU *bool `json:"gpu,omitempty"`
	// Icon optionally persists a custom icon chosen in the wizard atomically on install.
	Icon *stackIconRequest `json:"icon,omitempty"`
}

// handleInstall installs a catalog app end-to-end: resolve wizard input,
// provision host dirs, render the stack (compose + .env), optionally give it
// its own IP, and bring it up -- streaming the output back like up does.
func (s *server) handleInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req installRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", 400)
		return
	}
	// req.Name is the friendly DISPLAY name the user typed; the stack's stable
	// identity (dir, compose project, containers, volume paths) is a fresh
	// numeric id, so two installs of the same app can share a display name and
	// a later rename is a metadata-only edit.
	if !stack.ValidDisplayName(req.Name) {
		http.Error(w, "invalid name: letters, digits, spaces, '.', '_' and '-' only (max 64)", 400)
		return
	}
	// Values land in .env as KEY=VALUE lines: no line breaks or control chars.
	for k, v := range req.Values {
		if hasControlChars(k) || hasControlChars(v) {
			http.Error(w, "value for "+k+" contains control characters", 400)
			return
		}
	}
	for k, list := range req.Paths {
		for _, p := range list {
			if hasControlChars(k) || hasControlChars(p) {
				http.Error(w, "folder for "+k+" contains control characters", 400)
				return
			}
		}
	}
	id, release := s.manager.AllocateName(req.Name, req.AppID)
	defer release()
	installed := false // saved for good; see the network cleanup below
	m, err := manifest.Parse(req.Manifest)
	if err != nil {
		http.Error(w, "manifest: "+err.Error(), 400)
		return
	}
	if !catalog.CatalogVersionSupported(m.MinCatalogVersion) {
		http.Error(w, fmt.Sprintf("not installed: %s requires catalog version %s (this fjord supports up to %s)",
			cmp.Or(req.AppID, req.Name, "manifest"), strings.TrimSpace(m.MinCatalogVersion), catalog.SupportedCatalogVersion), http.StatusConflict)
		return
	}
	var catEntry catalog.Entry
	if s.cat != nil && req.AppID != "" {
		e, _, eerr := s.cat.AppEntry(r.Context(), strings.TrimSpace(req.Catalog), req.AppID)
		if errors.Is(eerr, catalog.ErrUnsupportedCatalogVersion) {
			http.Error(w, "not installed: "+eerr.Error(), http.StatusConflict)
			return
		}
		if eerr == nil {
			catEntry = e
		}
	}
	reqEng := cmp.Or(req.Engine, s.defaultEngine())
	entryLinux := s.effectiveOS() != "linux" && (s.isEntryLinuxOnly(catEntry) || hasLinuxPlatform(m.Compose(), nil))
	if entryLinux {
		if !s.linuxContainersEnabled() {
			http.Error(w, "not installed: Linux containers are disabled in Settings", http.StatusConflict)
			return
		}
		if !s.engineSupportsLinuxCompat(reqEng) {
			http.Error(w, fmt.Sprintf("%s requires Linux compatibility -- %s does not support linux/* containers", cmp.Or(req.AppID, req.Name), reqEng), http.StatusBadRequest)
			return
		}
	}
	reqs := slices.Clone(m.Requires)
	if entryLinux && !slices.Contains(reqs, "linuxulator") {
		reqs = append(reqs, "linuxulator")
	}
	if miss := s.missingRequirements(r.Context(), reqs, reqEng); len(miss) > 0 {
		http.Error(w, "not installed: "+formatMissingRequiresError(miss), http.StatusConflict)
		return
	}
	var gpuCfg *stack.GPUConfig
	gpuEnabled := false
	var gpuInfo doctor.GPUInfo
	if m.Hardware != nil && m.Hardware.GPU != nil {
		gpuCfg = stackGPUFromManifest(m.Hardware.GPU)
		gpuInfo = detectGPUFn()
		engOK, engReason := s.gpuSupportedForEngine(reqEng)
		wantGPU := m.Hardware.GPU.Mode == "required" || (req.GPU != nil && *req.GPU)
		if m.Hardware.GPU.Mode == "required" && !engOK {
			http.Error(w, "not installed: "+engReason, http.StatusConflict)
			return
		}
		if m.Hardware.GPU.Mode == "required" && !gpuInfo.Available {
			http.Error(w, "not installed: required host GPU (/dev/dri/renderD*) is not available on this host", http.StatusConflict)
			return
		}
		vendorOK, vendorReason := gpuVendorMatches(gpuCfg, gpuInfo)
		if m.Hardware.GPU.Mode == "required" && !vendorOK {
			http.Error(w, "not installed: "+vendorReason, http.StatusConflict)
			return
		}
		if wantGPU && engOK && gpuInfo.Available && vendorOK {
			gpuEnabled = true
		}
	}
	if req.Values == nil {
		req.Values = map[string]string{}
	}
	// The answers first: they add and drop services and set variables that
	// everything below resolves. On AppJail the bundle gets the same change
	// from each option's AppJail form, further down.
	// A data folder an option seeds says {{base}}/{{stack}}/...: this stack's
	// own directory, so two installs of one app never share a database dir.
	// Named by the id, unique among stacks: by display name, a second
	// "zensical" shared the first one's folder.
	slug, base := id, chooseAppData(req.AppData, s.appDataLocations())
	// Data kept from an earlier install under this name was set up with that
	// install's secrets; new made-up ones lock the app out of its database.
	dataDir := filepath.Join(base, slug)
	var reused []string
	if !req.FreshData {
		reused = reuseSecrets(s.fjordRoot, dataDir, m, req.Values)
	}
	answers, err := m.ApplyChoices(req.Choices, req.Values)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	// After the kept ones: a required secret still empty is made up, never
	// the catalog's placeholder.
	madeUp := m.MakeUpSecrets(req.Values)
	for k, v := range req.Values {
		if strings.Contains(v, "{{") {
			req.Values[k] = expandPathTemplate(v, slug, base)
		}
	}
	if req.Engine == "appjail" {
		if msg := appjailRefusal(m); msg != "" {
			http.Error(w, msg, 400)
			return
		}
		if b := m.Appjail(); b != nil {
			if missing := appjailShort(b, m.Picked(), m.Compose()); len(missing) > 0 {
				http.Error(w, fmt.Sprintf("%s can't run on AppJail yet: its AppJail bundle has no jail for %s. Install it on podman.",
					req.AppID, strings.Join(missing, ", ")), 400)
				return
			}
		}
	}
	// Remote folders (nfs:// / smb:// URLs) in a path list become named
	// volumes attached after the compose is rendered; host paths go through
	// the usual variable + multi-folder path. With one remote next to host
	// folders, everything lands as sub-folders of the mount point.
	remotes := map[string][]remoteFolder{}
	for name, list := range req.Paths {
		var locals []string
		for _, p := range list {
			if rf, ok := parseRemote(p); ok {
				remotes[name] = append(remotes[name], rf)
			} else if strings.TrimSpace(p) != "" {
				locals = append(locals, p)
			}
		}
		req.Paths[name] = locals
	}
	pathExpansions := applyPathLists(req.Values, req.Paths)
	for _, v := range m.Variables {
		if v.Type == "path" && v.Optional != true && len(remotes[v.Name]) > 0 && len(req.Paths[v.Name]) == 0 {
			http.Error(w, v.Name+" needs at least one host folder; remote folders mount alongside it", 400)
			return
		}
	}
	// Host paths may use {{stack}} / {{base}} (typed, or from a folder set):
	// resolve them now so Resolve sees concrete absolute paths, and queue the
	// ones that land inside the storage base -- this stack's own dirs -- for
	// provisioning alongside managed storage.
	pathVars := map[string]bool{}
	for _, v := range m.Variables {
		if v.Type == "path" {
			pathVars[v.Name] = true
		}
	}
	perStackDirs := expandPathTemplates(req.Values, pathExpansions, pathVars, slug, base)
	// A folder inside another stack's own directory is that stack's data.
	// The wizard offered exactly that for a second copy of an app, and two
	// stacks writing one database directory is not a thing to find out later.
	if existing, err := s.manager.List(); err == nil {
		if why := anotherStacksFolder(perStackDirs, base, slug, existing); why != "" {
			http.Error(w, why, http.StatusConflict)
			return
		}
	}

	// Managed storage lives at <base>/<slug>/... -- a human, discoverable path
	// (default /containers/tautulli/config, matching the common host convention)
	// rather than an opaque numeric-id dir. The slug comes from the display name;
	// a pre-existing dir is adopted, so migrating in place is just naming the
	// stack to match. Identity stays the numeric id; this path never moves on a
	// later rename.
	resolveVals := req.Values
	for _, v := range m.Variables {
		if v.Name == "TZ" && (v.Default == "" || v.Default == "UTC" || v.Default == "Etc/UTC") {
			if strings.TrimSpace(resolveVals["TZ"]) == "" {
				cp := make(map[string]string, len(resolveVals)+1)
				for k, val := range resolveVals {
					cp[k] = val
				}
				cp["TZ"] = s.effectiveTimezone()
				resolveVals = cp
			}
			break
		}
	}
	res, err := m.Resolve(resolveVals, slug, base)
	if err == nil && m.Names != nil {
		// The address fjord is opened at, as this request saw it: the
		// provider shows "Back to fjord" with it. The daemon has no better
		// idea of its own address than the browser that reached it.
		if name := varName(m.Names.ClientURL); name != "" {
			res.Env[name] = requestOrigin(r)
		}
		// Who this fjord is, so the provider can tell several apart.
		self := s.instance()
		if name := varName(m.Names.ClientID); name != "" {
			res.Env[name] = self.ID
		}
		if name := varName(m.Names.ClientName); name != "" {
			res.Env[name] = self.Label()
		}
	}
	if err != nil {
		http.Error(w, "invalid input: "+err.Error(), 400)
		return
	}
	res.Dirs = append(res.Dirs, perStackDirs...)
	composeYAML, err := composepkg.DropVolumesReferencing(m.Compose(), res.EmptyOptional)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// Optional ports left blank (an unused HTTPS listener) go the same way,
	// and settings, which reach the app unset rather than set to nothing.
	composeYAML, err = composepkg.DropPortsReferencing(composeYAML, res.EmptyOptional)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	composeYAML, err = composepkg.DropEnvReferencing(composeYAML, res.EmptyOptional)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if req.Tag != "" {
		// The tag is a variant of the app's own image; a database a choice
		// added keeps the tag it is pinned to.
		composeYAML, err = composepkg.SetRepoTag(composeYAML, s.cat.AppImageFor(req.Catalog, req.AppID), req.Tag)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	// A host-networked app (actual) publishes nothing: on the host's stack
	// its port is a host port. Taken off it, by the wizard's row or the
	// Services editor later, nothing reached it. Its web port is stashed
	// now, so every move off the host brings it back as ports.
	if composeYAML, err = seedHostPort(composeYAML, m.WebContainerPort(), res.Env); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// Built-ins chosen per service, carried to the appjail bundle below:
	// the compose is not where an appjail stack's networking lives.
	svcModes := map[string]string{}
	var plannedAtts []composepkg.Attachment
	// The built-ins are states rather than networks to attach to, so
	// attachments() is empty for them and nothing here used to act on one: an
	// install asking for "none" quietly landed on the bridge instead.
	perSvcList := len(req.Networks) > 0
	switch req.networkAction() {
	case netActionNone:
		composeYAML, err = composepkg.DisableNetwork(composeYAML)
	case netActionHost:
		composeYAML, err = composepkg.HostNetwork(composeYAML)
		// Every service shares the host's network: no container DNS, so a
		// part is found at 127.0.0.1, not by its name. Vikunja's MariaDB
		// choice sets VIKUNJA_DATABASE_HOST=mariadb -- right on a compose
		// network, unresolvable here.
		if err == nil {
			for k, v := range loopbackHostnames(m.Hostnames, composepkg.ParseServices(composeYAML, res.Env)) {
				res.Env[k] = v
			}
		}
	case netActionAttach:
		// Only when a stack-level network was named. An install that lists its
		// interfaces per service sends none, and checking the empty string
		// refused the install with `no network named ""`.
		if !perSvcList && req.Network != "" {
			if msg := s.networkUnusable(r.Context(), req.Engine, req.Network); msg != "" {
				http.Error(w, msg, 400)
				return
			}
		}
		// Specs are not networks: "private" names a segment this install
		// creates, so it cannot be looked up before it exists.
		var declared []composepkg.Attachment
		for _, a := range req.attachments() {
			if a.Network != "" && a.Network != manifest.NetworkPrivate {
				declared = append(declared, a)
			}
		}
		if msg := attachmentsUnusable(declared, s.engineNetworks(r.Context(), req.Engine)); msg != "" {
			http.Error(w, msg, 400)
			return
		}
		// The app says which of its services is the one people open and which
		// are its database and cache. Without that, choosing a network for
		// immich put its postgres on the LAN too.
		var names []string
		for _, svc := range composepkg.ParseServices(composeYAML, res.Env) {
			names = append(names, svc.Name)
		}
		// A refusal from here on leaves no stack, so the private network made
		// for it goes too.
		defer func() {
			if !installed {
				if be, ok := s.backend(cmp.Or(req.Engine, s.defaultEngine())); ok {
					s.dropPrivateNetwork(be, id)
				}
			}
		}()
		plan := withoutDropped(installNetworkPlan(req, m.Networking), m.Picked())
		atts, modes, planErr := planServiceNetworks(r.Context(), plan, req.attachments(), names,
			func() (string, error) { return s.ensurePrivateNetwork(r.Context(), req.Engine, id) })
		if planErr != nil {
			http.Error(w, "network: "+planErr.Error(), 400)
			return
		}
		if msg := bridgeMixUnsupported(req.Engine, atts); msg != "" {
			http.Error(w, msg, 400)
			return
		}
		if len(atts) > 0 {
			composeYAML, err = composepkg.InjectNetworks(composeYAML, atts)
		}
		// Services asking for a built-in are modes, not attachments, and are
		// set after: InjectNetworks clears the mode of anything it attaches.
		for svc, m := range req.NetworkModes {
			modes[svc] = m
		}
		svcModes, plannedAtts = modes, atts
		if err == nil && len(modes) > 0 {
			composeYAML, err = composepkg.SetServiceModes(composeYAML, modes)
		}
		// A service that ended up ONLY on this stack's private segment keeps
		// its published ports. Attaching stashes them because a container with
		// its own address on a real segment is the endpoint -- but a private
		// address is reachable from this host and nowhere else, so without
		// them the stack answers nowhere at all. That is what a host with no
		// attachable network gets, and immich came up healthy on 10.100.0.x
		// with no way to open it.
		if err == nil {
			composeYAML, err = composepkg.RepublishPorts(composeYAML, hostOnlyServices(atts, s.hostOnlyNetworks(r.Context(), req.Engine, privateNetworkName(id))))
		}
	}
	if err != nil {
		http.Error(w, "network: "+err.Error(), 400)
		return
	}
	// Folder lists: a variable with several folders (host and/or remote)
	// becomes sub-folders of its mount point, named uniquely in ONE pass so a
	// host "/mnt/home/alice" and a remote ".../sea/alice" can't both claim
	// /movies/alice. A lone remote folder takes the mount point itself.
	// Remote volumes are created on the engine this install runs on, not
	// the default one -- a podman install on a host whose default is appjail
	// must still get its NFS volume from podman.
	volBackend := s.primaryBackend()
	if be, ok := s.backend(req.Engine); ok {
		volBackend = be
	}
	if len(remotes) > 0 && !volBackend.Capabilities().RemoteVolumes {
		http.Error(w, "remote folders (nfs://, smb://) need an engine that supports them", 400)
		return
	}
	vctx, vcancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer vcancel()
	for name := range pathVars {
		var locals []string
		for _, e := range pathExpansions {
			if e.Var == name {
				locals = e.Hosts
			}
		}
		if locals == nil && req.Values[name] != "" && len(remotes[name]) > 0 {
			locals = []string{req.Values[name]}
		}
		rs := remotes[name]
		if len(locals)+len(rs) < 2 && len(rs) == 0 {
			continue // single host folder: the plain ${VAR} mount stands
		}
		dest := composepkg.MountTargetOf(m.Compose(), name)
		if dest == "" {
			log.Printf("install %s: %s has extra folders but no volume mount in the compose; skipped", id, name)
			continue
		}
		nested := len(locals)+len(rs) > 1
		// Candidate names per folder: basename, then parent-basename, then a
		// numeric suffix -- uniqueSubfolders picks the first free one.
		var cands [][]string
		for _, h := range locals {
			cands = append(cands, subfolderCandidates(h))
		}
		for _, rf := range rs {
			cands = append(cands, subfolderCandidates(rf.Server+"/"+strings.Trim(rf.Path, "/")))
		}
		names := uniqueSubfolders(cands)
		if nested && len(locals) > 0 {
			mounts := make([]composepkg.FolderMount, len(locals))
			for i, h := range locals {
				mounts[i] = composepkg.FolderMount{Host: h, Sub: names[i]}
			}
			composeYAML, err = composepkg.ExpandFolderMountsNamed(composeYAML, name, mounts, false)
			if err != nil {
				http.Error(w, "folder mounts: "+err.Error(), 500)
				return
			}
		}
		for i, rf := range rs {
			vol, err := ensureRemoteVolume(vctx, volBackend, rf)
			if err != nil {
				http.Error(w, err.Error(), 502)
				return
			}
			at := dest
			if nested {
				at = strings.TrimRight(dest, "/") + "/" + names[len(locals)+i]
			}
			composeYAML, err = composepkg.AttachVolume(composeYAML, composepkg.FirstService, vol, at, nil)
			if err != nil {
				http.Error(w, "attach "+vol+": "+err.Error(), 500)
				return
			}
		}
	}

	// A new install takes one policy, the wizard's or the Settings default,
	// whatever the catalog wrote: its composes say always or unless-stopped
	// by habit, and a database a choice added says always beside an app that
	// says unless-stopped. One answer per stack, changed on the stack page.
	// On an engine that restarts on exit it goes in the compose; on one that
	// does not, in the state below.
	var restartState string
	if be, ok := s.backend(cmp.Or(req.Engine, s.defaultEngine())); ok && len(be.Capabilities().RestartPolicies) > 0 {
		caps := be.Capabilities()
		policy := defaultRestartFor(loadSettings(s.fjordRoot), cmp.Or(req.Engine, s.defaultEngine()), caps)
		if req.Restart != nil {
			r, err := checkRestart(*req.Restart, caps)
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			policy = r
		}
		if !caps.RestartOnExit {
			restartState = policy.String()
		} else if set, err := composepkg.SetRestart(composeYAML, policy); err == nil {
			composeYAML = set
		}
	}
	// Bind the stack to its engine (chosen or default), honored only if it's
	// actually available; falls back to the default otherwise.
	eng := req.Engine
	if _, ok := s.backend(eng); !ok {
		eng = s.defaultEngine()
	}
	// The color startup banner of daemonless images (see banner.go). The
	// value goes in the compose's .env here; a director bundle writes its
	// own .env below (directorEnv), and a default put in res.Env now would
	// override one the bundle carries.
	if composeYAML, err = bannerCompose(composeYAML, res.Env); err != nil {
		http.Error(w, "banner: "+err.Error(), 500)
		return
	}
	if eng != "appjail" && res.Env[bannerVar] == "" && strings.Contains(composeYAML, "${"+bannerVar+"}") {
		res.Env[bannerVar] = bannerDefault
	}
	// Persist the catalog's web-endpoint hint in the saved compose (compose on
	// disk is the source of truth; podman-compose ignores x-* keys). Without it
	// host-net stacks have no discoverable web link -- nothing is published.
	if m.WebPort != "" || len(m.NameEnv) > 0 {
		composeYAML += "\n" + xFjordNote + "x-fjord:\n"
		if m.WebPort != "" {
			composeYAML += fmt.Sprintf("  web_port: %q\n", m.WebPort)
		}
		if m.WebHTTPS {
			composeYAML += "  web_https: true\n"
		}
		if m.OwnOrigin {
			composeYAML += "  own_origin: true\n"
		}
		// Kept with the stack, like own_origin: the names it gets later are
		// filled into these (see applyNameEnv).
		if len(m.NameEnv) > 0 {
			composeYAML += "  name_env:\n"
			for _, k := range slices.Sorted(maps.Keys(m.NameEnv)) {
				composeYAML += fmt.Sprintf("    %s: %q\n", k, m.NameEnv[k])
			}
		}
	}
	// So the stack's parts can find each other: each service's consumers get
	// its NAME, which container DNS resolves on any network they share.
	for k, v := range serviceHostnames(m.Hostnames, plannedAtts, svcModes) {
		res.Env[k] = v
	}
	st := &stack.Stack{Name: id, Compose: composeYAML, Env: buildEnv(res.Env)}
	// A taken address or port is refused before anything is written, with
	// the reason on one line: refused after the save, the stack was left
	// saved and stopped, and the wizard showed only "pre-flight failed".
	if c := s.conflicts(r.Context(), st, fixInWizard); len(c) > 0 {
		http.Error(w, "not installed: "+strings.Join(c, "; "), http.StatusConflict)
		return
	}
	updatedCompose, linuxCompat, why := s.prepareInstallPlatforms(r.Context(), st, eng, catEntry)
	if why != "" {
		http.Error(w, "not installed: "+why, http.StatusConflict)
		return
	}
	if linuxCompat && !slices.Contains(reqs, "linuxulator") {
		if miss := s.missingRequirements(r.Context(), []string{"linuxulator"}, eng); len(miss) > 0 {
			http.Error(w, "not installed: "+formatMissingRequiresError(miss), http.StatusConflict)
			return
		}
	}
	if updatedCompose != "" && updatedCompose != st.Compose {
		composeYAML = updatedCompose
		st.Compose = updatedCompose
	}
	if gpuEnabled && gpuCfg != nil {
		if cdiErr := s.ensureFreeBSDGPUCDI(gpuInfo, eng); cdiErr != nil {
			http.Error(w, "not installed: configure GPU CDI spec: "+cdiErr.Error(), http.StatusInternalServerError)
			return
		}
		gpuCompose, gerr := composepkg.SetServiceGPU(st.Compose, gpuCfg.Services, true, gpuInfo.Devices, gpuInfo.GIDs, gpuCfg.Env)
		if gerr != nil {
			http.Error(w, "not installed: gpu config: "+gerr.Error(), http.StatusInternalServerError)
			return
		}
		composeYAML = gpuCompose
		st.Compose = gpuCompose
	}
	dirYML := ""
	makejailYML := ""
	if eng == "appjail" && m.Appjail() != nil {
		if resolvedBundle, berr := withAppjailChoices(m.Appjail(), m.Picked()); berr == nil {
			dirYML = resolvedBundle.Director
			makejailYML = resolvedBundle.Makejail
		} else {
			dirYML = m.Appjail().Director
			makejailYML = m.Appjail().Makejail
		}
	}
	if elevated := elevatedCapabilities(elevatedSpec{Compose: st.Compose, Env: res.Env, Director: dirYML, Makejail: makejailYML}, s.elevatedCapConfig()); len(elevated) > 0 {
		if !s.requireStepUp(w, r) {
			return
		}
	}
	var resolvedIcon *resolvedStackIcon
	if req.Icon != nil {
		var iconErr *stackIconError
		resolvedIcon, iconErr = s.resolveStackIcon(r.Context(), *req.Icon)
		if iconErr != nil {
			http.Error(w, iconErr.msg, iconErr.status)
			return
		}
	}
	// Only now, as the folders are made: a refusal above moves nothing.
	asideNote := ""
	if req.FreshData {
		note, err := s.setAsideKeptData(r.Context(), dataDir, slug)
		if err != nil {
			http.Error(w, "not installed: could not start fresh: "+err.Error(), http.StatusConflict)
			return
		}
		asideNote = note
	}
	// Made only now, so a refusal above leaves no empty folders behind.
	ownDataset := s.appDataset(r.Context(), base, slug, res.Dirs)
	createdDirs, err := provisionInstallDirs(res.Dirs)
	if err != nil {
		http.Error(w, "provision: "+err.Error(), 500)
		return
	}
	if err := s.manager.Save(st); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// On appjail with a director bundle, materialize it into the stack dir:
	// appjail-director.yml + Makejail + template.conf + a director-filled .env
	// (overwriting the compose .env Save just wrote). The engine drives
	// appjail-director for any stack whose dir has an appjail-director.yml, so
	// this one write is what routes the stack onto the director path.
	if eng == "appjail" {
		b := m.Appjail()
		if b == nil {
			// An appjail stack IS a director project; without the bundle there
			// is nothing to run. Say so instead of leaving a stack that can't
			// start (the stack dir is removed again below).
			_ = s.manager.Delete(id)
			http.Error(w, "this app's catalog entry has no AppJail bundle (the catalog was built without dbuild, or the app opts out with appjail: false); install it on podman, or refresh the catalog", 400)
			return
		}
		b, err := withAppjailChoices(b, m.Picked())
		if err != nil {
			_ = s.manager.Delete(id)
			http.Error(w, "appjail bundle: "+err.Error(), 500)
			return
		}
		// A picked option's jail is found by its name on the project's
		// network -- on host networking 127.0.0.1, set above.
		if req.networkAction() != netActionHost {
			for k, v := range appjailHostnames(id, m.Picked()) {
				res.Env[k] = v
			}
		}
		// Written whether or not the bundle's .env lists them: the director
		// substitutes its 127.0.0.1 default for a variable that is missing.
		hostEnv := jailHostnames(id, serviceHostnames(m.Hostnames, plannedAtts, svcModes))
		// What the plan made of the request, as the compose got: one network
		// named for the whole stack is per service by now (immich's database
		// private), and the raw request put every jail on the LAN.
		atts := plannedAtts
		if len(atts) == 0 {
			atts = req.attachments()
		}
		stackMode := ""
		switch req.networkAction() {
		case netActionNone:
			stackMode = composepkg.None
		case netActionHost:
			stackMode = composepkg.Host
		}
		ajEnv := res.Env
		if strings.TrimSpace(ajEnv["TZ"]) == "" {
			cp := make(map[string]string, len(ajEnv)+1)
			for k, val := range ajEnv {
				cp[k] = val
			}
			cp["TZ"] = s.effectiveTimezone()
			ajEnv = cp
		}
		env, err := writeAppjailBundle(st.Dir, id, b, ajEnv, hostEnv, composeYAML, atts, svcModes, stackMode)
		if err != nil {
			// Gone again, as above: a stack left with a compose and no bundle
			// is listed with no engine and can never start.
			_ = s.manager.Delete(id)
			http.Error(w, "appjail bundle: "+err.Error(), 500)
			return
		}
		if gpuEnabled && gpuCfg != nil {
			if gerr := updateStackDirectorGPUFile(st.Dir, gpuCfg.Services, true, gpuInfo.Devices, gpuInfo.GIDs, gpuCfg.Env); gerr != nil {
				_ = s.manager.Delete(id)
				http.Error(w, "appjail GPU config: "+gerr.Error(), http.StatusInternalServerError)
				return
			}
		}
		st.Env = env
	}
	// One state.json write with everything install knows, instead of four
	// load-modify-save round-trips leaving intermediate files behind.
	now := time.Now().UTC().Format(time.RFC3339)
	rpPolicy := ""
	if ownDataset != "" {
		rpPolicy, _, _ = restorePointSettingsOf(loadSettings(s.fjordRoot))
	}
	startAfter := req.Start == nil || *req.Start
	desiredState := "running"
	if !startAfter {
		desiredState = "stopped"
	}
	var pendingHints []string
	if gpuEnabled && gpuCfg != nil && strings.TrimSpace(gpuCfg.Hint) != "" {
		pendingHints = append(pendingHints, stack.HintGPU)
	}
	if m != nil && m.Login != nil {
		if _, ok := resolveLogin(*m.Login, res.Env); ok {
			pendingHints = append(pendingHints, stack.HintLogin)
		}
	}
	st.State = &stack.State{
		Origin:             stack.OriginInfo{Type: "catalog", AppID: req.AppID, Catalog: strings.TrimSpace(req.Catalog)},
		DesiredState:       desiredState,
		Engine:             eng,
		Restart:            restartState,
		DisplayName:        strings.TrimSpace(req.Name),
		Choices:            answers,
		SecretSums:         installSecretSums(m, res.Env),
		Dataset:            ownDataset,
		RestorePointPolicy: rpPolicy,
		InstalledAt:        now,
		UpdatedAt:          now,
		GPU:                gpuCfg,
		GPUEnabled:         gpuEnabled,
		PendingHints:       pendingHints,
	}
	if resolvedIcon != nil {
		if _, err := writeStackIcon(st.Dir, resolvedIcon.ext, resolvedIcon.data); err != nil {
			log.Printf("install %s: persist icon: %v", id, err)
		}
	} else if s.cat != nil {
		copyStackIcon(st.Dir, s.cat.AppIconPathFor(req.Catalog, req.AppID)) // keep the icon with the stack
	}
	st.Icon, st.IconRev = stack.IconInfo(st.Dir)
	if err := s.manager.SaveState(id, st.State); err != nil {
		log.Printf("install %s: persist state: %v", id, err)
	}
	if err := saveSecrets(s.fjordRoot, dataDir, m, res.Env); err != nil {
		log.Printf("install %s: keep secrets with the data: %v", id, err)
	}
	installed = true
	// Data kept from an earlier install is this stack's again.
	forgetKept(s.fjordRoot, dataDir)
	// Held for the whole bring-up, pull included: a Start pressed meanwhile is
	// refused instead of running a second up that races this one (jellyfin on
	// army got two, one of which died on "name already in use").
	unlock, ok := lockStackAs(id, "installing")
	if !ok {
		w.Header().Set("X-Fjord-Stack-Id", id)
		http.Error(w, anotherOperation(id), http.StatusConflict)
		return
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), actionTimeout())
	defer cancel()
	// The client sent a display name but the stack's id was allocated here --
	// hand it back on EVERY response from here on (the stack exists on disk
	// now, even when the bring-up is refused), so the UI can navigate to it
	// instead of keeping a phantom "installing:<name>" draft.
	w.Header().Set("X-Fjord-Stack-Id", id)
	if req.KeepUpToDate != nil {
		policy := updates.Off
		if *req.KeepUpToDate {
			policy = updates.Minors
		}
		if err := s.manager.SetUpdatePolicy(id, string(policy), nil); err != nil {
			log.Printf("install %s: keep up to date: %v", id, err)
		}
	}
	if !startAfter {
		msg := asideNote + secretsNote(m, dataDir, reused, madeUp) +
			"[fjord] Stack created (stopped). Edit compose.yaml or .env, then Start when ready.\n"
		streamOutput(w, s.recordOutcome(id, "install", newNote(history.Install, triggerOf(r)), io.NopCloser(strings.NewReader(msg))))
		return
	}
	// The stack is saved either way (so the user can edit ports and start it),
	// but abort the bring-up with a clear message if it can't bind its ports.
	if problems := s.preflightCreated(ctx, st, createdDirs); len(problems) > 0 {
		http.Error(w, "pre-flight failed (stack saved, not started):\n  "+strings.Join(problems, "\n  "), 409)
		return
	}
	// Watched where the engine can: a crash loop at install raises the
	// failure banner, as it does after an update.
	be := s.backendFor(st)
	defer s.invalidateDiskUsage(be)
	up := be.Up
	if iw, ok := be.(engine.InstallWatcher); ok {
		up = iw.UpWatched
	}
	chose := s.chooseAddresses(ctx, st)
	stream, err := up(watchable(ctx, id), st)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if chose != "" {
		stream = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(strings.NewReader(chose), stream), stream}
	}
	if note := asideNote + secretsNote(m, dataDir, reused, madeUp); note != "" {
		stream = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(strings.NewReader(note), stream), stream}
	}
	streamOutput(w, s.recordOutcome(id, "install", newNote(history.Install, triggerOf(r)), s.nameAfter(ctx, st, req.GivenName, requestOrigin(r), s.keepAfter(ctx, st, stream))))
}

// provisionInstallDirs creates each resolved directory with its manifest
// ownership and mode, recording which paths were freshly created so SELinux
// pre-flight treats them as fjord's own rather than pre-existing host folders.
func provisionInstallDirs(dirs []manifest.ProvisionDir) (map[string]bool, error) {
	created := map[string]bool{}
	for _, d := range dirs {
		made, err := manifest.MkdirOwned(d.Path, d.Mode, d.Uid, d.Gid)
		if err != nil {
			return nil, err
		}
		if made {
			created[filepath.Clean(d.Path)] = true
		}
	}
	return created, nil
}

// xFjordNote sits above the x-fjord block in a saved compose. web_port is
// the port the page is published on at this host's address; an app with
// its own address answers on its container port instead, and Open uses
// that. Read beside "Open 192.168.86.14:80", a bare web_port: 8094 looked
// like a contradiction.
const xFjordNote = "# x-fjord is fjord's own: web_port is where the page is published at this\n" +
	"# host's address. On its own address the app answers on its container port.\n"

// secretsNote is the first lines of an install's output: which passwords
// were kept or made up. A names provider's key and setup token are fjord's
// own, not the person's: they are left out, and the line says what comes
// next instead. "See the stack's .env" sent people digging for the setup
// token that the Finish setup row carries.
func secretsNote(m *manifest.Manifest, dataDir string, reused, madeUp []string) string {
	own := map[string]bool{}
	if m.Names != nil {
		own[varName(m.Names.Key)] = true
		own[varName(m.Names.SetupToken)] = true
		own[varName(m.Names.ClientURL)] = true
		own[varName(m.Names.ClientID)] = true
		own[varName(m.Names.ClientName)] = true
	}
	var theirs []string
	for _, v := range madeUp {
		if !own[v] {
			theirs = append(theirs, v)
		}
	}
	var note string
	if len(reused) > 0 {
		note = fmt.Sprintf("[fjord] Existing data in %s: kept the passwords it was set up with (%s).\n",
			dataDir, strings.Join(reused, ", "))
	}
	if len(theirs) > 0 {
		note += fmt.Sprintf("[fjord] Made up %s (see the stack's .env).\n", strings.Join(theirs, ", "))
	}
	if m.Names != nil {
		note += "[fjord] Paired with fjord. Next: Finish setup, on its page, and your apps get names.\n"
	}
	return note
}

// pathExpansion is a host-path variable whose folder list has more than one
// entry, to be expanded into N binds after the compose is rendered.
type pathExpansion struct {
	Var   string
	Hosts []string
}

// applyPathLists folds the wizard's per-variable folder lists into values (the
// first folder is the variable's value) and returns the variables that need
// multi-bind expansion, in a deterministic order.
func applyPathLists(values map[string]string, paths map[string][]string) []pathExpansion {
	names := make([]string, 0, len(paths))
	for name := range paths {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []pathExpansion
	for _, name := range names {
		var hosts []string
		for _, h := range paths[name] {
			if h = strings.TrimSpace(h); h != "" {
				hosts = append(hosts, h)
			}
		}
		if len(hosts) == 0 {
			continue
		}
		values[name] = hosts[0]
		if len(hosts) > 1 {
			out = append(out, pathExpansion{Var: name, Hosts: hosts})
		}
	}
	return out
}

// pathTemplateRe matches the placeholders allowed in host paths. {{base}} is
// the older spelling of {{appdata}}; both stay accepted.
var pathTemplateRe = regexp.MustCompile(`\{\{\s*(stack|appdata|base)\s*\}\}`)

// expandPathTemplate substitutes {{stack}} (the app's folder name / storage
// slug) and {{appdata}} (the App data folder) in one host path.
func expandPathTemplate(p, slug, base string) string {
	return pathTemplateRe.ReplaceAllStringFunc(p, func(m string) string {
		if strings.Contains(m, "stack") {
			return slug
		}
		return base
	})
}

// expandPathTemplates resolves placeholders in every path variable's value and
// multi-folder expansion in place, and returns the resolved paths that live
// under base (i.e. belong to this stack) as dirs to provision. Paths elsewhere
// on the host are the user's and are left alone.
func expandPathTemplates(values map[string]string, exps []pathExpansion, pathVars map[string]bool, slug, base string) []manifest.ProvisionDir {
	var dirs []manifest.ProvisionDir
	seen := map[string]bool{}
	own := func(p string) {
		// Cleaned, and never with "..": "/containers/app/../../etc" starts
		// with /containers/ and was provisioned as the app's (review 1.3).
		if strings.Contains("/"+p+"/", "/../") {
			return
		}
		p = filepath.Clean(p)
		if strings.HasPrefix(p, strings.TrimRight(base, "/")+"/") && !seen[p] {
			seen[p] = true
			dirs = append(dirs, manifest.ProvisionDir{Path: p, Uid: 1000, Gid: 1000, Mode: 0o755})
		}
	}
	for name := range pathVars {
		if v, ok := values[name]; ok && v != "" {
			values[name] = expandPathTemplate(v, slug, base)
			own(values[name])
		}
	}
	for i := range exps {
		for j, h := range exps[i].Hosts {
			exps[i].Hosts[j] = expandPathTemplate(h, slug, base)
			own(exps[i].Hosts[j])
		}
	}
	return dirs
}

// subfolderCandidates lists sub-folder names for a path in preference order:
// its basename, then "<parent>-<basename>" (both path-safe).
func subfolderCandidates(p string) []string {
	p = strings.Trim(p, "/")
	parts := strings.Split(p, "/")
	base := composepkg.SubfolderName(parts[len(parts)-1])
	if base == "" {
		base = "folder"
	}
	out := []string{base}
	if len(parts) > 1 {
		if parent := composepkg.SubfolderName(parts[len(parts)-2]); parent != "" {
			out = append(out, parent+"-"+base)
		}
	}
	return out
}

// uniqueSubfolders assigns each folder the first candidate no other folder
// has taken, falling back to a numeric suffix, so N folders never map to the
// same mount destination.
func uniqueSubfolders(cands [][]string) []string {
	used := map[string]bool{}
	out := make([]string, len(cands))
	for i, cs := range cands {
		chosen := ""
		for _, c := range cs {
			if !used[c] {
				chosen = c
				break
			}
		}
		if chosen == "" {
			base := cs[0]
			for n := 2; ; n++ {
				if c := fmt.Sprintf("%s-%d", base, n); !used[c] {
					chosen = c
					break
				}
			}
		}
		used[chosen] = true
		out[i] = chosen
	}
	return out
}

// anotherStacksFolder names the first of dirs (this install's own folders,
// under base) that sits in a different existing stack's folder, as a
// refusal; "" when none does. A stack's folder is <base>/<its slug>.
func anotherStacksFolder(dirs []manifest.ProvisionDir, base, slug string, existing []*stack.Stack) string {
	owner := map[string]string{}
	for _, st := range existing {
		display := st.Name
		if st.State != nil && st.State.DisplayName != "" {
			display = st.State.DisplayName
		}
		// Its id, and its display name (how older installs named the folder).
		for _, s := range []string{st.Name, storageSlug(display, st.Name)} {
			if s != slug {
				owner[s] = display
			}
		}
	}
	root := strings.TrimRight(base, "/") + "/"
	for _, d := range dirs {
		// Cleaned first: "/containers/app/../other/data" is other's.
		path := filepath.Clean(d.Path)
		rel := strings.TrimPrefix(path, root)
		if rel == path {
			continue
		}
		top, _, _ := strings.Cut(rel, "/")
		if name, ok := owner[top]; ok {
			return fmt.Sprintf("%s is inside %s's folder (%s%s) -- give this install a folder of its own", path, name, root, top)
		}
	}
	return ""
}

// installSecretSums are the sums of the secrets an install sets up with: the
// baseline a later Save is compared against (see secretChangeWarnings).
func installSecretSums(m *manifest.Manifest, env map[string]string) map[string]string {
	out := map[string]string{}
	for _, v := range m.Variables {
		if v.Type == "secret" && env[v.Name] != "" {
			out[v.Name] = secretSum(env[v.Name])
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
