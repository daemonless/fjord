package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/lannet"
	"github.com/daemonless/fjord/pkg/stack"
)

// handleNetworks lists (GET) or creates (POST) the networks that give a stack
// its own IP. Creation takes the runtime-neutral engine.NetworkSpec; the
// backend translates it (a CNI conflist on FreeBSD podman, a virtualnet on
// appjail).
func (s *server) handleNetworks(w http.ResponseWriter, r *http.Request) {
	if msg := s.namedEngineMissing(r); msg != "" {
		http.Error(w, msg, 400)
		return
	}
	switch r.Method {
	case http.MethodGet:
		var nets []engine.Network
		var err error
		be := s.backendForRequest(r)
		if r.URL.Query().Get("engine") != "" || r.URL.Query().Get("stack") != "" {
			// Scoped: what THIS engine can attach to, for an install or a
			// stack's own view.
			nets, err = be.Networks(r.Context())
		} else {
			nets, err = s.allNetworks(r.Context())
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		nets = s.decorateNetworks(r.Context(), be, nets)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(nets)
	case http.MethodPost:
		var spec engine.NetworkSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || spec.Name == "" {
			http.Error(w, "name required", 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if spec.Parent != "" && spec.Subnet != "" {
			parents, _ := s.backendForRequest(r).NetworkParents(ctx)
			if msg := s.wireMismatch(spec.Parent, spec.Subnet, parents); msg != "" {
				http.Error(w, msg, 400)
				return
			}
		}
		n, err := s.backendForRequest(r).CreateNetwork(ctx, spec)
		if err != nil {
			// The backend validates the spec (name, subnet, gateway-in-subnet);
			// those are the user's input, so they are 400s, not gateway errors.
			http.Error(w, err.Error(), 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(n)
	default:
		http.Error(w, "method not allowed", 405)
	}
}

// decorateNetworks populates PrivateFor, AddressSource, Bridge, Static, Subnet6,
// Gateway6, and wire warnings on a network list.
func (s *server) decorateNetworks(ctx context.Context, be engine.Backend, nets []engine.Network) []engine.Network {
	if nets == nil {
		nets = []engine.Network{} // encode [] not null so the UI can .length it
	}
	// One place for both engines: the bridge is the host's, not either
	// runtime's, and neither backend has a reason to report it itself.
	// Whose each private segment is, named. Every response says it, so it
	// does not matter which request the UI happened to make.
	var stackNames []string
	if list, err := s.manager.List(); err == nil {
		for _, st := range list {
			stackNames = append(stackNames, st.Name)
		}
	}
	labelPrivateNetworks(nets, stackNames)
	for i, n := range nets {
		d, ok := hostnet.Get(n.Name)
		if !ok {
			// Not a conflist: the engine owns it and allocates on it.
			nets[i].AddressSource = "engine"
		} else {
			if n.Bridge == "" {
				nets[i].Bridge = d.Bridge
			}
			nets[i].Static = d.Static
			nets[i].Subnet6, nets[i].Gateway6 = d.Subnet6, d.Gateway6
			nets[i].RangeStart, nets[i].RangeEnd = d.RangeStart, d.RangeEnd
			nets[i].MTU = d.MTU
			switch {
			case d.DHCP:
				nets[i].AddressSource = "dhcp"
			case d.Static:
				nets[i].AddressSource = "static"
			default:
				nets[i].AddressSource = "pool"
			}
		}
		nets[i].Editable = networkEditMode(nets[i])
	}
	s.populateNetworkUsers(nets)
	if be != nil {
		if parents, err := be.NetworkParents(ctx); err == nil {
			s.markWireWarnings(nets, parents)
		}
	}
	return nets
}

// networkEditMode reports what edits the UI should offer for n:
// "full" when idle, "safe" when apps are attached to a CNI conflist,
// "locked" when apps are attached to a non-conflist backend, or "" when not
// user-editable (engine defaults, stack-owned private segments, or non-LAN
// networks with no parent bridge/interface).
func networkEditMode(n engine.Network) string {
	if n.Private || n.OwnedBy != "" || n.Leftover || n.AddressSource == "engine" || n.Bridge == "" {
		return ""
	}
	if len(n.UsedBy) == 0 {
		return "full"
	}
	if hostnet.HasLiveConflist(n.Name) && n.Driver == hostnet.LANType {
		return "safe"
	}
	return "locked"
}

// populateNetworkUsers turns each network's raw UsedBy names plus fjord's own
// stack declarations and cached live status into deduplicated NetworkUser rows.
func (s *server) populateNetworkUsers(nets []engine.Network) {
	if s.manager == nil || len(nets) == 0 {
		return
	}
	type stackNetRef struct {
		stack       string
		displayName string
		ip          string
		ip6         string
		pinned      bool
		running     bool
		containers  map[string]bool
	}
	byNet := map[string][]*stackNetRef{}
	list, err := s.manager.List()
	if err == nil {
		for _, entry := range list {
			st, gerr := s.manager.Get(entry.Name)
			if gerr != nil {
				continue
			}
			atts := stackAttachments(st)
			if len(atts) == 0 {
				continue
			}
			displayName := ""
			if st.State != nil {
				displayName = st.State.DisplayName
			}
			liveSt, hasLive := s.live.peek(st.Name)
			perNet := map[string]*stackNetRef{}
			for _, a := range atts {
				if a.Network == "" {
					continue
				}
				ref := perNet[a.Network]
				if ref == nil {
					ref = &stackNetRef{
						stack:       st.Name,
						displayName: displayName,
						containers:  map[string]bool{},
					}
					perNet[a.Network] = ref
				}
				if a.IP != "" && ref.ip == "" {
					ref.ip = a.IP
					ref.pinned = true
				}
				if a.IP6 != "" && ref.ip6 == "" {
					ref.ip6 = a.IP6
					ref.pinned = true
				}
			}
			if hasLive {
				for _, c := range liveSt.Containers {
					isRun := c.State == "running"
					for netName, ref := range perNet {
						if c.Name != "" {
							ref.containers[c.Name] = true
						}
						if isRun {
							ref.running = true
						}
						if addr := c.Addresses[netName]; addr != "" {
							if strings.Contains(addr, ":") {
								if ref.ip6 == "" {
									ref.ip6 = addr
								}
							} else if ref.ip == "" {
								ref.ip = addr
							}
						}
					}
				}
			}
			for netName, ref := range perNet {
				byNet[netName] = append(byNet[netName], ref)
			}
		}
	}

	for i := range nets {
		n := &nets[i]
		refs := byNet[n.Name]
		matched := map[string]bool{}
		var users []engine.NetworkUser
		for _, ref := range refs {
			for _, u := range n.UsedBy {
				if u == ref.stack || ref.containers[u] || strings.HasPrefix(u, ref.stack+"_") || strings.HasPrefix(u, ref.stack+"-") {
					matched[u] = true
					if u != ref.stack {
						ref.running = true
					}
				}
			}
			users = append(users, engine.NetworkUser{
				Stack:       ref.stack,
				DisplayName: ref.displayName,
				IP:          ref.ip,
				IP6:         ref.ip6,
				Pinned:      ref.pinned,
				Running:     ref.running,
			})
		}
		for _, u := range n.UsedBy {
			if matched[u] {
				continue
			}
			users = append(users, engine.NetworkUser{
				Container: u,
				Running:   true,
			})
		}
		sort.Slice(users, func(a, b int) bool {
			la := users[a].DisplayName
			if la == "" {
				la = users[a].Stack
			}
			if la == "" {
				la = users[a].Container
			}
			lb := users[b].DisplayName
			if lb == "" {
				lb = users[b].Stack
			}
			if lb == "" {
				lb = users[b].Container
			}
			return strings.ToLower(la) < strings.ToLower(lb)
		})
		n.Users = users
	}
}

func stackAttachments(st *stack.Stack) []composepkg.Attachment {
	if st == nil {
		return nil
	}
	if st.Director != "" {
		return directorAttachmentsWithCompose(st.Director, st.Compose)
	}
	atts := composepkg.AttachedNetworks(st.Compose)
	if len(atts) == 0 {
		for _, list := range composepkg.ServiceAttachments(st.Compose) {
			atts = append(atts, list...)
		}
	}
	return atts
}

// networksForEngine returns the decorated network list for engineName (or
// allNetworks when engineName is empty).
func (s *server) networksForEngine(ctx context.Context, engineName string) ([]engine.Network, error) {
	be, ok := s.backend(engineName)
	if !ok {
		be = s.primaryBackend()
	}
	var nets []engine.Network
	var err error
	if engineName != "" {
		nets, err = be.Networks(ctx)
	} else {
		nets, err = s.allNetworks(ctx)
	}
	if err != nil {
		return nil, err
	}
	return s.decorateNetworks(ctx, be, nets), nil
}

// networkUsers reports what is attached to a network, across every engine that
// can say. Best effort: an engine that cannot answer contributes nothing
// rather than blocking a delete.
func (s *server) networkUsers(ctx context.Context, name string) []string {
	nets, err := s.allNetworks(ctx)
	if err != nil {
		return nil
	}
	for _, n := range nets {
		if n.Name == name {
			return n.UsedBy
		}
	}
	return nil
}

// migrateSharedDefault turns the one shared default into a per-engine one.
//
// There used to be a global default plus per-engine overrides, and the page
// wrote whichever one it guessed a row meant: the same button set the shared
// value on a network both engines could use, and this engine's on one they
// could not. Two meanings, one control, and the shared value could name a
// network the other engine has no way to attach to.
//
// So the old value is copied out to each engine that can actually use it and
// then dropped. A built-in goes to all of them -- that is what the shared one
// did -- while a named network only reaches the engines that list it. Runs
// once: after the write there is nothing left to migrate.
func (s *server) migrateSharedDefault(ctx context.Context) {
	want := loadSettings(s.fjordRoot).DefaultNetwork
	if want == "" {
		return
	}
	var usable []string
	for _, name := range s.engineNames() {
		if composepkg.BuiltIn(want) {
			usable = append(usable, name)
			continue
		}
		be, ok := s.backend(name)
		if !ok {
			continue
		}
		nets, err := be.Networks(ctx)
		if err != nil {
			continue // can't say; leave this engine for the next read
		}
		for _, n := range nets {
			if n.Name == want {
				usable = append(usable, name)
				break
			}
		}
	}
	if err := updateSettings(s.fjordRoot, func(st *savedSettings) {
		if st.DefaultNetworkFor == nil {
			st.DefaultNetworkFor = map[string]string{}
		}
		for _, e := range usable {
			if _, taken := st.DefaultNetworkFor[e]; !taken {
				st.DefaultNetworkFor[e] = want
			}
		}
		st.DefaultNetwork = ""
	}); err != nil {
		log.Printf("migrating the shared default network: %v", err)
	}
}

// handleDefaultNetwork reads and sets the network new installs start on.
//
// The bridge is the right default for one machine with one app on it, and the
// wrong one the moment an operator has decided every stack gets its own
// address: they then pick the same network in every install, and forgetting
// once is a stack that silently binds host ports instead.
func (s *server) handleDefaultNetwork(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.migrateSharedDefault(r.Context())
		w.Header().Set("Content-Type", "application/json")
		st := loadSettings(s.fjordRoot)
		forEngine := st.DefaultNetworkFor
		if forEngine == nil {
			forEngine = map[string]string{}
		}
		json.NewEncoder(w).Encode(map[string]any{"forEngine": forEngine})
	case http.MethodPost:
		var req struct {
			Network string `json:"network"`
			// Which engine this default is for. There is no other kind: a
			// default belongs to an engine, because the network it names may
			// be one only that engine can attach to.
			Engine string `json:"engine"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON payload", 400)
			return
		}
		if req.Engine == "" {
			http.Error(w, "engine required: a default network belongs to one engine", 400)
			return
		}
		if _, ok := s.backend(req.Engine); !ok {
			http.Error(w, "no engine named "+req.Engine+" on this host", 400)
			return
		}
		// "" clears it, and the two built-ins are always valid -- they are
		// states rather than networks, so there is nothing to look up.
		// Anything else has to exist now, or every install afterwards fails
		// on a network that was renamed or removed.
		if req.Network != "" && !composepkg.BuiltIn(req.Network) {
			nets, err := s.allNetworks(r.Context())
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			// Which are some stack's private segment is worked out here, as
			// for the list: the engines' own records do not say.
			var names []string
			if stacks, err := s.manager.List(); err == nil {
				for _, st := range stacks {
					names = append(names, st.Name)
				}
			}
			labelPrivateNetworks(nets, names)
			var found *engine.Network
			for i := range nets {
				if nets[i].Name == req.Network {
					found = &nets[i]
					break
				}
			}
			if found == nil {
				http.Error(w, "no network named "+req.Network+" on this host", 400)
				return
			}
			if msg := notADefault(*found); msg != "" {
				http.Error(w, msg, 400)
				return
			}
		}
		if err := updateSettings(s.fjordRoot, func(st *savedSettings) {
			if st.DefaultNetworkFor == nil {
				st.DefaultNetworkFor = map[string]string{}
			}
			if req.Network == "" {
				delete(st.DefaultNetworkFor, req.Engine)
				return
			}
			st.DefaultNetworkFor[req.Engine] = req.Network
		}); err != nil {
			http.Error(w, "persist: "+err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"network": req.Network})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

// handleNetworkSetup re-renders one parent-setup snippet with the choices the
// host cannot make for itself: which NIC is cabled to the segment the
// containers belong on, and which VLAN the switch tags on that port.
func (s *server) handleNetworkSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	b, ok := s.backendForRequest(r).(engine.NetworkSetupper)
	if !ok {
		http.Error(w, "this engine has no parent setup to vary", 404)
		return
	}
	q := r.URL.Query()
	ps, err := b.ParentSetup(r.Context(), q.Get("kind"), q.Get("nic"), q.Get("vlan"))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ps)
}

// handleNetworkKinds reports the kinds of network the selected engine can
// create, and which spec fields each uses, so the UI builds its form from the
// engine's own declaration instead of branching on an engine name. An empty
// list means this engine creates no networks (e.g. podman on Linux).
func (s *server) handleNetworkKinds(w http.ResponseWriter, r *http.Request) {
	if msg := s.namedEngineMissing(r); msg != "" {
		http.Error(w, msg, 400)
		return
	}
	if e := r.URL.Query().Get("engine"); e != "" {
		be := s.backendForRequest(r)
		caps := be.Capabilities()
		kinds := be.NetworkKinds()
		if kinds == nil {
			kinds = []engine.NetworkKind{}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"kinds": kinds, "note": caps.NetworkNote, "canRemove": caps.NetworkRemove,
		})
		return
	}
	// Unscoped: every kind any engine can make, tagged with which one makes
	// it, so the form offers a kind rather than making the user pick an
	// engine and then discover what that engine happens to support.
	kinds := []engine.NetworkKind{}
	at := map[string]int{} // kind id -> its slot in kinds
	notes := []string{}
	// engineNames puts the default engine first, so the first declaration of
	// a kind wins: the one that will make it unless the user says otherwise.
	// The rest only add themselves to Engines -- two engines offering the
	// same kind is one row on the form, not two.
	for _, name := range s.engineNames() {
		be, ok := s.backend(name)
		if !ok {
			continue
		}
		caps := be.Capabilities()
		for _, k := range be.NetworkKinds() {
			// One row per kind, listing every engine that offers it. Whether
			// the engine MATTERS is Shared's job: a LAN network is the host's
			// and any engine can attach to the same one, while a private
			// network belongs to whichever engine made it -- so the form asks
			// which, rather than the answer falling out of engine order.
			if i, seen := at[k.ID]; seen {
				kinds[i].Engines = append(kinds[i].Engines, name)
				continue
			}
			k.Engine = name
			k.Engines = []string{name}
			at[k.ID] = len(kinds)
			kinds = append(kinds, k)
		}
		// Whenever there is one, not only when the engine offers nothing at
		// all. Since a private network works everywhere, "offers nothing"
		// stopped happening -- and the note explaining why the LAN option is
		// missing went with it, leaving the feature looking absent rather
		// than unavailable.
		if caps.NetworkNote != "" {
			notes = append(notes, caps.NetworkNote)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"kinds": kinds, "note": strings.Join(notes, " "), "canRemove": true,
	})
}

// handleNetworkParents lists host interfaces a "lan" network can attach to.
// Empty for engines whose networks take no parent.
func (s *server) handleNetworkParents(w http.ResponseWriter, r *http.Request) {
	if msg := s.namedEngineMissing(r); msg != "" {
		http.Error(w, msg, 400)
		return
	}
	parents, err := s.backendForRequest(r).NetworkParents(r.Context())
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if parents == nil {
		parents = []engine.NetworkParent{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(parents)
}

// handleNetworkDelete removes a network: DELETE /api/networks/<name>[?force=true].
// editNetwork changes a network that already exists, in place.
//
// editNetwork handles PUT /api/networks/<name>.
//
// While apps or containers are attached, only safe non-breaking edits on CNI
// conflists are allowed (pool range, gateway, MTU, IPv6 segment, or recorded
// DHCP segment), and every stack's pinned IPv4/IPv6 addresses are verified
// against the prospective network before writing. Breaking fields (parent
// bridge, address mode, IPv4 subnet on pool/static) and non-conflist backends
// (netavark, Linux macvlan, AppJail) require 0 attached apps.
func (s *server) editNetwork(w http.ResponseWriter, r *http.Request, name string) {
	var req struct {
		Parent        *string `json:"parent"`
		AddressSource *string `json:"addressSource"`
		Subnet        *string `json:"subnet"`
		Gateway       *string `json:"gateway"`
		RangeStart    *string `json:"rangeStart"`
		RangeEnd      *string `json:"rangeEnd"`
		Subnet6       *string `json:"subnet6"`
		Gateway6      *string `json:"gateway6"`
		MTU           *int    `json:"mtu"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", 400)
		return
	}
	if req.Parent == nil && req.AddressSource == nil && req.Subnet == nil && req.Gateway == nil &&
		req.RangeStart == nil && req.RangeEnd == nil && req.Subnet6 == nil && req.Gateway6 == nil && req.MTU == nil {
		http.Error(w, "nothing to change", 400)
		return
	}

	cur, ok := hostnet.Get(name)
	if !ok {
		http.Error(w, fmt.Sprintf("network %q not found", name), http.StatusNotFound)
		return
	}
	// Only active CNI LAN conflists (epair) can be rewritten in place; NAT
	// bridge networks and netavark/macvlan networks are recreated when idle.
	inPlaceConflist := hostnet.HasLiveConflist(name) && cur.Type == hostnet.LANType

	// Check BOTH live engine attachments and declared stacks.
	attachedSet := map[string]bool{}
	for _, u := range s.networkUsers(r.Context(), name) {
		attachedSet[u] = true
	}
	for _, st := range s.stackNetworkUsers()[name] {
		attachedSet[st] = true
	}
	attachedCount := len(attachedSet)

	curMode := lannet.ModeOf(cur)
	if attachedCount > 0 {
		if !inPlaceConflist {
			http.Error(w, fmt.Sprintf(
				"%s cannot be edited while %d %s attached: this network backend fixes network settings when created. Move or stop them first.",
				name, attachedCount, map[bool]string{true: "app is", false: "apps are"}[attachedCount == 1]),
				http.StatusConflict)
			return
		}
		if req.Parent != nil && strings.TrimSpace(*req.Parent) != cur.Bridge {
			http.Error(w, fmt.Sprintf(
				"Cannot change the bridge while %d %s attached.",
				attachedCount, map[bool]string{true: "app is", false: "apps are"}[attachedCount == 1]),
				http.StatusConflict)
			return
		}
		if req.AddressSource != nil && strings.TrimSpace(*req.AddressSource) != curMode {
			http.Error(w, fmt.Sprintf(
				"Cannot change how addresses are assigned while %d %s attached.",
				attachedCount, map[bool]string{true: "app is", false: "apps are"}[attachedCount == 1]),
				http.StatusConflict)
			return
		}
		if curMode != "dhcp" && req.Subnet != nil && strings.TrimSpace(*req.Subnet) != cur.Subnet {
			http.Error(w, fmt.Sprintf(
				"Cannot change the IPv4 subnet while %d %s attached: running containers hold addresses in %s.",
				attachedCount, map[bool]string{true: "app is", false: "apps are"}[attachedCount == 1], cur.Subnet),
				http.StatusConflict)
			return
		}
	}

	patch := lannet.EditPatch{
		Parent:        req.Parent,
		AddressSource: req.AddressSource,
		Subnet:        req.Subnet,
		Gateway:       req.Gateway,
		RangeStart:    req.RangeStart,
		RangeEnd:      req.RangeEnd,
		Subnet6:       req.Subnet6,
		Gateway6:      req.Gateway6,
		MTU:           req.MTU,
	}
	spec, err := lannet.MergeSpec(cur, patch)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}

	// Verify no stack's pinned IPv4/IPv6 address on this network would be broken.
	nextNet := hostnet.Network{
		Name:       name,
		Bridge:     spec.Parent,
		DHCP:       spec.AddressSource == "dhcp",
		Static:     spec.AddressSource == "static",
		Subnet:     spec.Subnet,
		Gateway:    spec.Gateway,
		RangeStart: spec.RangeStart,
		RangeEnd:   spec.RangeEnd,
		Subnet6:    spec.Subnet6,
		Gateway6:   spec.Gateway6,
		MTU:        spec.MTU,
	}
	if conflict := s.pinnedConflictOnEdit(name, nextNet); conflict != "" {
		http.Error(w, conflict, http.StatusConflict)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if spec.Kind != "nat" && spec.Parent != "" && spec.Subnet != "" && (spec.Parent != cur.Bridge || spec.Subnet != cur.Subnet) {
		if be := s.backendForRequest(r); be != nil {
			if parents, perr := be.NetworkParents(ctx); perr == nil {
				if msg := s.wireMismatch(spec.Parent, spec.Subnet, parents); msg != "" {
					http.Error(w, msg, 400)
					return
				}
			}
		}
	}

	if inPlaceConflist {
		if err := lannet.Edit(name, patch); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
	} else {
		// Idle non-conflist or NAT bridge network: remove and recreate cleanly,
		// restoring the previous spec on failure.
		be := s.backendForRequest(r)
		if be == nil {
			http.Error(w, "no container engine available", 503)
			return
		}
		oldSpec, _ := lannet.MergeSpec(cur, lannet.EditPatch{})
		if err := be.RemoveNetwork(ctx, name, false); err != nil {
			if errors.Is(err, engine.ErrInUse) {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			http.Error(w, err.Error(), 502)
			return
		}
		if _, err := be.CreateNetwork(ctx, spec); err != nil {
			_, _ = be.CreateNetwork(ctx, oldSpec)
			http.Error(w, err.Error(), 400)
			return
		}
	}

	log.Printf("network %s: updated (mode=%s, subnet=%s, subnet6=%s, mtu=%d)", name, spec.AddressSource, spec.Subnet, spec.Subnet6, spec.MTU)
	n, ok := hostnet.Get(name)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(n)
}

// pinnedConflictOnEdit checks whether changing network name to nextNet would
// invalidate any stack's pinned IPv4 or IPv6 address on that network.
func (s *server) pinnedConflictOnEdit(name string, nextNet hostnet.Network) string {
	if s.manager == nil {
		return ""
	}
	list, err := s.manager.List()
	if err != nil {
		return ""
	}
	for _, entry := range list {
		st, err := s.manager.Get(entry.Name)
		if err != nil {
			continue
		}
		for _, a := range stackAttachments(st) {
			if a.Network != name {
				continue
			}
			if a.IP != "" {
				if msg := addressUnusable(a.IP, nextNet); msg != "" {
					return fmt.Sprintf("Cannot save: %s has pinned address %s (%s).", st.Name, a.IP, msg)
				}
			}
			if a.IP6 != "" {
				if nextNet.Subnet6 == "" && !nextNet.Static {
					return fmt.Sprintf("Cannot remove IPv6: %s has pinned IPv6 address %s on %s.", st.Name, a.IP6, name)
				}
				if msg := address6Unusable(a.IP6, nextNet); msg != "" {
					return fmt.Sprintf("Cannot save: %s has pinned IPv6 address %s (%s).", st.Name, a.IP6, msg)
				}
			}
		}
	}
	return ""
}

func (s *server) handleNetworkDelete(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/networks/")
	if name == "" || name == "parents" || name == "kinds" {
		http.Error(w, "name required", 400)
		return
	}
	if base, ok := strings.CutSuffix(name, "/remake"); ok && r.Method == http.MethodPost {
		if !hostnet.NameRe.MatchString(base) {
			http.Error(w, fmt.Sprintf("invalid network name %q", base), http.StatusBadRequest)
			return
		}
		s.remakeNetwork(w, r, base)
		return
	}
	if !hostnet.NameRe.MatchString(name) {
		http.Error(w, fmt.Sprintf("invalid network name %q", name), http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodPut {
		s.editNetwork(w, r, name)
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", 405)
		return
	}
	force := r.URL.Query().Get("force") == "true"
	// Asked before the engine is, because the engine cannot answer it: it
	// knows what is attached now, not what is configured to attach. A stopped
	// stack is attached to nothing, so its network deleted cleanly and the
	// stack came back to a name that no longer resolves. The UI greys the
	// button out for the same reason, but the rule belongs here -- the button
	// is not the only way to reach this.
	if !force {
		if users := s.stackNetworkUsers()[name]; len(users) > 0 {
			http.Error(w, fmt.Sprintf(
				"%s is still the network for %s -- move %s onto another one first, or it comes back to a network that is not there",
				name, strings.Join(users, ", "),
				map[bool]string{true: "that stack", false: "those stacks"}[len(users) == 1]),
				http.StatusConflict)
			return
		}
	}
	if err := s.backendForRequest(r).RemoveNetwork(r.Context(), name, force); err != nil {
		// Attached containers are a 409 the UI can act on (offer force).
		if errors.Is(err, engine.ErrInUse) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		// A LAN network is a conflist: a file fjord wrote on the host, not an
		// object belonging to whichever engine happens to read it. When the
		// engine that normally manages it is uninstalled, the engine that is
		// left refuses and names one that is not there -- leaving a network
		// nothing on the page can remove. Removing the file is the same
		// operation that engine would have performed.
		if def, ok := hostnet.Get(name); ok && def.Type == "epair" && !force {
			if users := s.networkUsers(r.Context(), name); len(users) > 0 {
				http.Error(w, fmt.Sprintf("%s is attached to %s", name, strings.Join(users, ", ")), http.StatusConflict)
				return
			}
			if rmErr := os.Remove(hostnet.ConflistPath(name)); rmErr == nil {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"status":"deleted"}`))
				return
			}
		}
		http.Error(w, err.Error(), 502)
		return
	}
	// A default pointing at a network that no longer exists is a value nothing
	// can act on: the wizard skips it, the Networks page shows no Default mark,
	// and the setting sits there being wrong. Deleting the network is the
	// moment to clear it.
	cur := loadSettings(s.fjordRoot)
	isDefault := false
	for _, v := range cur.DefaultNetworkFor {
		isDefault = isDefault || v == name
	}
	if isDefault {
		if err := updateSettings(s.fjordRoot, func(st *savedSettings) {
			for e, v := range st.DefaultNetworkFor {
				if v == name {
					delete(st.DefaultNetworkFor, e)
				}
			}
		}); err != nil {
			log.Printf("clearing default network after deleting %s: %v", name, err)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"deleted"}`))
}

// networkUnusable reports why an engine cannot place a stack on the requested
// network, or "" when it can. Returning a reason is the point: writing a
// network into a stack the engine then ignores produces a running stack on a
// silently different address, which looks like a working install until
// something tries to reach the address that was asked for.
// attachmentsUnusable reports why a set of attachments cannot be honoured,
// before anything is created.
//
// A static network allocates nothing, so a stack joining one without an
// address cannot start. appjail said so when it generated the director; podman
// did not, and the install ran to the point of `podman-compose up` failing
// with "IP address not provided by IPAM" -- leaving a stack on disk whose
// container would never start. The rule belongs to the NETWORK, so it is
// checked once here for whichever engine is asked.
// engineNets is what the engine says it can attach to, for the networks no
// conflist describes. Only conflist networks used to be checked, so an address
// on one the ENGINE allocates went through untouched: 192.168.86.1 on
// appjail's ajnet (10.0.0.0/10) was written into the director, and the jail
// failed to come up long afterwards. The engine reports the segment, which is
// all the containment rules need.
//
// Its gateway is not carried over. On a network the engine allocates on, the
// address it calls the gateway is also the first one it hands out -- ajnet's
// range starts AT 10.0.0.1 -- so refusing that one would refuse an address
// that works. The network and broadcast addresses are still out: appjail's own
// range stops short of both.
func attachmentsUnusable(atts []composepkg.Attachment, engineNets []engine.Network) string {
	for _, a := range atts {
		n, ok := hostnet.Get(a.Network)
		if !ok {
			for _, en := range engineNets {
				if en.Name == a.Network && en.Subnet != "" {
					n, ok = hostnet.Network{Subnet: en.Subnet}, true
					break
				}
			}
		}
		if !ok {
			continue
		}
		// A v6 address is checked whether or not a v4 one came with it: a
		// dual-stack attachment carries both, and a v6-only one carries only
		// the second. Asking for v6 on a network that has no v6 segment is
		// worth saying so, rather than writing an address nothing routes.
		if a.IP6 != "" {
			if n.Subnet6 == "" && !n.Static {
				return a.Network + " has no IPv6 segment, so " + a.IP6 + " cannot be reached on it"
			}
			if msg := address6Unusable(a.IP6, n); msg != "" {
				return msg + " (" + a.Network + ")"
			}
		}
		if a.IP == "" {
			if n.Static && a.IP6 == "" {
				return "an address is required to attach to " + a.Network +
					": nothing allocates on that network -- every stack brings its own address"
			}
			continue
		}
		if msg := addressUnusable(a.IP, n); msg != "" {
			return msg + " (" + a.Network + ")"
		}
	}
	return ""
}

// addressUnusable checks an address a stack asked for against the network it is
// joining.
//
// Nothing checked this: "1" was accepted and written straight into `ifconfig
// sb_x:1/24`, which FreeBSD read as 0.0.0.1 -- a jail that comes up looking
// configured and can reach nothing. appjail validates for its own virtual
// networks and says so well; on a host bridge nobody was checking at all.
func addressUnusable(addr string, n hostnet.Network) string {
	ip := net.ParseIP(addr)
	if ip == nil {
		return addr + " is not an IPv4 address"
	}
	if ip.To4() == nil {
		return addr + " is an IPv6 address; it belongs in the IPv6 field"
	}
	if n.Subnet == "" {
		return "" // segment unknown; nothing to check it against
	}
	_, cidr, err := net.ParseCIDR(n.Subnet)
	if err != nil {
		return ""
	}
	if !cidr.Contains(ip) {
		return addr + " is not in " + n.Subnet
	}
	// The network and broadcast addresses are not hosts. Writing one produces
	// an interface that looks configured and answers nothing.
	ones, bits := cidr.Mask.Size()
	if ones < bits {
		if ip.Mask(cidr.Mask).Equal(ip.To4()) {
			return addr + " is the network address of " + n.Subnet + ", not a host in it"
		}
		bcast := make(net.IP, len(cidr.IP.To4()))
		copy(bcast, cidr.IP.To4())
		for i := range bcast {
			bcast[i] |= ^cidr.Mask[i]
		}
		if bcast.Equal(ip.To4()) {
			return addr + " is the broadcast address of " + n.Subnet + ", not a host in it"
		}
	}
	if n.Gateway != "" && n.Gateway == ip.String() {
		return addr + " is the gateway for " + n.Subnet
	}
	return ""
}

// address6Unusable is addressUnusable for the other family.
//
// Deliberately not the same function with a flag. The v4 checks that matter --
// network address, broadcast address -- do not transfer: IPv6 has no broadcast
// at all, and the all-zeros address of a prefix is the subnet-router anycast
// address rather than something a host must avoid. Sharing the code would have
// meant sharing rules that are wrong here.
func address6Unusable(addr string, n hostnet.Network) string {
	ip := net.ParseIP(addr)
	if ip == nil {
		return addr + " is not an IPv6 address"
	}
	if ip.To4() != nil {
		return addr + " is an IPv4 address; it belongs in the IPv4 field"
	}
	if ip.IsUnspecified() {
		return ":: is the unspecified address, not a host"
	}
	if ip.IsMulticast() {
		return addr + " is a multicast address, not a host"
	}
	if n.Subnet6 == "" {
		return "" // no v6 segment recorded; nothing to check it against
	}
	_, cidr, err := net.ParseCIDR(n.Subnet6)
	if err != nil {
		return ""
	}
	if !cidr.Contains(ip) {
		return addr + " is not in " + n.Subnet6
	}
	if n.Gateway6 != "" && n.Gateway6 == ip.String() {
		return addr + " is the gateway for " + n.Subnet6
	}
	return ""
}

// engineNetworks is what one engine says it can attach to, or nil when it
// cannot say. Used to check an address against a network the engine allocates
// on, which no conflist describes.
func (s *server) engineNetworks(ctx context.Context, engineName string) []engine.Network {
	be, ok := s.backend(engineName)
	if !ok {
		return nil
	}
	nets, err := be.Networks(ctx)
	if err != nil {
		return nil
	}
	return nets
}

func (s *server) networkUnusable(ctx context.Context, engineName, network string) string {
	if network == composepkg.Bridge {
		return "" // every engine has one; it is written as the compose default
	}
	be, ok := s.backend(engineName)
	if !ok {
		return ""
	}
	nets, err := be.Networks(ctx)
	if err != nil {
		return "" // can't verify; let the attach itself report a problem
	}
	for _, n := range nets {
		if n.Name == network {
			return ""
		}
	}
	offers := engineName + " has no networks it can use"
	var names []string
	for _, n := range nets {
		names = append(names, n.Name)
	}
	if len(names) > 0 {
		offers = engineName + " can use: " + strings.Join(names, ", ")
	}
	// A name the OTHER engine owns is the common way to land here, and "not
	// available" reads like a bug when the network is listed on the Networks
	// page. Say whose it is and why that stops this engine using it.
	if all, err := s.allNetworks(ctx); err == nil {
		for _, n := range all {
			if n.Name != network || len(n.Engines) == 0 {
				continue
			}
			return fmt.Sprintf("%q belongs to %s, which hands out its addresses itself: %s attaching as well would put two allocators on one segment. A network both engines can share is defined on the host instead -- %s",
				network, strings.Join(n.Engines, " and "), engineName, offers)
		}
	}
	return fmt.Sprintf("no network named %q on this host -- %s", network, offers)
}

// allNetworks merges every engine's view into one list, recording which
// engines can attach to each. The same LAN bridge is reported by both
// runtimes; that is one network, not two.
// stackNetworkUsers maps each network to the stacks whose own configuration
// puts them on it, running or not.
//
// The engines answer a different question: what is attached RIGHT NOW. So a
// stopped stack was attached to nothing, the network it depends on looked
// unused, and the page offered to delete it -- which it then did, leaving the
// stack naming a network that no longer exists.
func (s *server) stackNetworkUsers() map[string][]string {
	list, err := s.manager.List()
	if err != nil {
		return nil
	}
	out := map[string][]string{}
	for _, entry := range list {
		// List gives names, not contents -- the compose and the director are
		// only read by Get, and they are where the attachment is written.
		st, err := s.manager.Get(entry.Name)
		if err != nil {
			continue
		}
		atts := composepkg.AttachedNetworks(st.Compose)
		if len(atts) == 0 {
			for _, list := range composepkg.ServiceAttachments(st.Compose) {
				atts = append(atts, list...)
			}
		}
		if st.Director != "" {
			atts = directorAttachmentsWithCompose(st.Director, st.Compose)
		}
		seen := map[string]bool{}
		for _, a := range atts {
			if a.Network != "" && !seen[a.Network] {
				seen[a.Network] = true
				out[a.Network] = append(out[a.Network], st.Name)
			}
		}
	}
	return out
}

func (s *server) allNetworks(ctx context.Context) ([]engine.Network, error) {
	byName := map[string]*engine.Network{}
	var order []string
	for _, name := range s.engineNames() {
		be, ok := s.backend(name)
		if !ok {
			continue
		}
		nets, err := be.Networks(ctx)
		if err != nil {
			continue // one engine being unreachable must not empty the page
		}
		for _, n := range nets {
			cur, seen := byName[n.Name]
			if !seen {
				cp := n
				cp.Engines = []string{name}
				byName[n.Name] = &cp
				order = append(order, n.Name)
				continue
			}
			cur.Engines = append(cur.Engines, name)
			// Engines describe the same network differently: podman knows the
			// conflist's subnet, appjail knows which jails are on the bridge.
			// Keep whatever is populated.
			if cur.Subnet == "" {
				cur.Subnet, cur.Gateway = n.Subnet, n.Gateway
			}
			if cur.Problem == "" {
				cur.Problem = n.Problem
			}
			cur.UsedBy = append(cur.UsedBy, n.UsedBy...)
		}
	}
	declared := s.stackNetworkUsers()
	out := make([]engine.Network, 0, len(order))
	for _, name := range order {
		n := *byName[name]
		// A stack and the container it owns are one entry, not two: the engine
		// reports "zensical_zensical_1" and the stack is "zensical", and
		// listing both said the same thing twice in a sentence that reads as a
		// list of separate things.
		seen := map[string]bool{}
		for _, u := range n.UsedBy {
			seen[u] = true
		}
		for _, st := range declared[name] {
			if seen[st] {
				continue
			}
			owned := false
			for _, u := range n.UsedBy {
				if strings.HasPrefix(u, st+"_") {
					owned = true
					break
				}
			}
			if owned {
				continue
			}
			n.UsedBy = append(n.UsedBy, st)
			seen[st] = true
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// engineNames lists the registered engines, default first so its description
// of a shared network wins.
func (s *server) engineNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := []string{}
	if _, ok := s.backends[s.defEngine]; ok {
		names = append(names, s.defEngine)
	}
	for n := range s.backends {
		if n != s.defEngine {
			names = append(names, n)
		}
	}
	return names
}

// handleNetworkSuggest answers "give me a range nothing else uses" for a
// private network: GET /api/networks/suggest.
//
// The host is in a far better position to answer than the operator, who would
// otherwise be recalling every network already defined and every address on
// every interface in order to invent one that does not collide.
func (s *server) handleNetworkSuggest(w http.ResponseWriter, r *http.Request) {
	if msg := s.namedEngineMissing(r); msg != "" {
		http.Error(w, msg, 400)
		return
	}
	used := []*net.IPNet{}
	// Every network any engine knows about.
	if nets, err := s.allNetworks(r.Context()); err == nil {
		for _, n := range nets {
			if _, c, err := net.ParseCIDR(n.Subnet); err == nil {
				used = append(used, c)
			}
		}
	}
	// ...and every segment this host is already on, which a new private
	// network must not shadow -- routing to it would break the moment it did.
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if c, ok := a.(*net.IPNet); ok && c.IP.To4() != nil {
				used = append(used, c)
			}
		}
	}
	subnet := lannet.FreeSubnet(used)
	if subnet == "" {
		http.Error(w, "every private range this host could use is already taken -- enter a subnet yourself", 409)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"subnet": subnet})
}

// notADefault says why a network cannot be where new installs go, "" when it
// can: a stack's own private segment holds that stack's parts, and the page
// offered every multi-service install's left-over segment as a default.
func notADefault(n engine.Network) string {
	if !n.Private {
		return ""
	}
	owner := "a stack"
	if n.OwnedBy != "" {
		owner = n.OwnedBy
	}
	return n.Name + " is " + owner + "'s private network: it holds that stack's own parts and is not somewhere to put an app"
}

// remakeNetwork makes a network an earlier network backend left behind again
// in the form the runtime loads now, under the same name.
func (s *server) remakeNetwork(w http.ResponseWriter, r *http.Request, name string) {
	be, ok := s.backendForRequest(r).(engine.NetworkRemaker)
	if !ok {
		http.Error(w, "this engine has no network to make again", http.StatusBadRequest)
		return
	}
	n, err := be.RemakeNetwork(r.Context(), name)
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, engine.ErrInUse) {
			code = http.StatusConflict
		}
		http.Error(w, err.Error(), code)
		return
	}
	log.Printf("network %s: made again for the runtime's current network backend", name)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(n)
}
