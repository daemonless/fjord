package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/registry"
	"github.com/daemonless/fjord/pkg/sbom"
	"github.com/daemonless/fjord/pkg/stack"
	"github.com/daemonless/fjord/pkg/updates"
)

// saveRequest is the /api/stacks/<n>/save payload: the editable stack fields
// plus an optional macvlan attachment applied to the compose before writing.
// Network/IP are only sent when a stack is first created/attached, not on
// every edit.
// attachments mirrors installRequest.attachments: the list when given, else
// the single Network/IP/MAC triple.
func (r saveRequest) attachments() []composepkg.Attachment {
	if len(r.Networks) > 0 {
		return r.Networks
	}
	if r.Network == "" || composepkg.BuiltIn(r.Network) {
		return nil
	}
	return []composepkg.Attachment{{Network: r.Network, IP: r.IP, MAC: r.MAC}}
}

type saveRequest struct {
	Compose string `json:"compose"`
	Env     string `json:"env"`
	// BaseHash is the composeHash the editor loaded. A save whose base no
	// longer matches the file is refused -- see stackSave.
	BaseHash string `json:"baseHash,omitempty"`
	// Director/Makejail are the appjail-director.yml and Makejail: accepted on
	// create when Engine is appjail (a native appjail stack, no compose), and on
	// edit only for a stack that already runs via director (a compose stack
	// can't sprout one).
	Director string `json:"director,omitempty"`
	Makejail string `json:"makejail,omitempty"`
	// Engine binds a NEW stack to a runtime (podman|appjail); ignored on edit.
	Engine string `json:"engine,omitempty"`
	// DisplayName labels a NEW stack (renaming an existing one is /rename).
	DisplayName string `json:"displayName,omitempty"`
	Network     string `json:"network,omitempty"` // attach the stack to this macvlan network
	IP          string `json:"ip,omitempty"`      // optional predictable IP within it
	MAC         string `json:"mac,omitempty"`     // optional pinned MAC, for a DHCP reservation
	// Networks is the full list when a stack takes more than one interface;
	// Network/IP/MAC above remain the single-network form.
	Networks []composepkg.Attachment `json:"networks,omitempty"`
	// NetworkModes is service -> built-in (host/bridge/none). A mode is set ON
	// the service rather than joined, so it cannot travel as an attachment --
	// and without it there was no way to take one service off the host's stack
	// while leaving the others, which is what the per-service editor is for.
	NetworkModes map[string]string `json:"networkModes,omitempty"`
	// One-shot volume attachment: mount the named volume at VolumePath.
	Volume     string `json:"volume,omitempty"`
	VolumePath string `json:"volumePath,omitempty"`
	VolumeRO   bool   `json:"volumeRO,omitempty"`
}

// handleStacksList lists stacks with their compose/.env and live container
// status. Carrying the (small) compose text here lets the dashboard derive
// tags and links for every tile from one request instead of one per stack.
func (s *server) handleStacksList(w http.ResponseWriter, r *http.Request) {
	stacks, err := s.manager.List()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	enriched := make([]stackWithStatus, 0, len(stacks))
	// All at once: one by one, a busy engine cost the list statusWait per
	// stack.
	statuses := make([]engine.StackStatus, len(stacks))
	var wg sync.WaitGroup
	for i, st := range stacks {
		if full, err := s.manager.Get(st.Name); err == nil {
			stacks[i] = full
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i] = s.live.get(s.backendFor(stacks[i]), stacks[i], statusWait)
		}()
	}
	wg.Wait()
	now := time.Now()
	saved := loadSettings(s.fjordRoot)
	for i, st := range stacks {
		status := statuses[i]
		s.health.observeContainers(st.Name, &status, now)
		// The list needs the networks too: without them its Open link cannot
		// tell "publishes on the host" from "has its own address", and builds
		// a host URL that times out.
		atts := composepkg.AttachedNetworks(st.Compose)
		if st.Director != "" {
			atts = directorAttachmentsWithCompose(st.Director, st.Compose)
		} else {
			nameIfaces(atts)
		}
		svcs := stackServices(st, status)
		linuxCompat := s.isStackLinuxCompat(st)
		applyJailInterfaces(s.backendFor(st), st, linuxCompat, atts, svcs)
		// The list is every stack at once: it carries what links and tags
		// need from .env, not the passwords (the stack's own page has them).
		// Redact a shallow copy so st.Env is never mutated concurrently.
		cp := *st
		cp.Env = redactSecrets(st.Env)
		row := stackWithStatus{Stack: &cp, Status: status, Networks: atts, Busy: busyWith(st.Name),
			NetworkMode: composepkg.NetworkMode(st.Compose),
			Services:    svcs,
			LinkHost:    linkHost(svcs, ownAddress),
			Restart:     s.restartViewOf(st, saved),
			Recovery:    s.recoveryViewOf(st),
			LinuxCompat: linuxCompat}
		// The legacy single-network fields. With per-service networking they
		// are an arbitrary pick among several, so nothing new should read them
		// -- Services carries the truth, and LinkHost the one answer the UI
		// needs. Kept because older clients still ask for them.
		if len(atts) > 0 {
			row.Network, row.NetworkIP, row.NetworkMAC = atts[0].Network, atts[0].IP, atts[0].MAC
			row.OwnAddress = ownAddress(atts[0].Network)
		}
		enriched = append(enriched, row)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(enriched)
}

// ownAddress reports whether a network gives a container an address of its
// own on a real segment, rather than one behind the host's NAT.
//
// The network's own definition says which: an epair (FreeBSD) or a macvlan
// (Linux) puts the container on the LAN's segment, any other driver is a
// bridge the runtime NATs. Guessing
// from "is it attached" gets a private network wrong -- it is attached, and
// its 10.x address is no more reachable from a browser than the default
// bridge's is.
func ownAddress(network string) bool {
	def, ok := hostnet.Get(network)
	return ok && (def.Type == "epair" || def.Type == "macvlan")
}

// nameIfaces fills in what a container will call each interface. podman numbers
// them from eth0 in attachment order; appjail names them after the option that
// made them, which directorAttachments reports instead.
func nameIfaces(atts []composepkg.Attachment) {
	for i := range atts {
		atts[i].Iface = fmt.Sprintf("eth%d", i)
	}
}

// handleStackRoutes dispatches /api/stacks/<name>[/<action>].
func (s *server) handleStackRoutes(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/stacks/"), "/")
	// The name becomes a host path component; the mux only canonicalises
	// literal dots, so an escaped %2E%2E still arrives here as "..".
	if !stack.ValidName(parts[0]) {
		http.Error(w, "invalid stack name: start with a letter or digit and use letters, digits, '_' or '-' (max 63); 'reorder' is reserved", 400)
		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			s.stackDetail(w, r, parts[0])
			return
		case http.MethodDelete:
			s.stackDelete(w, parts[0], r.URL.Query().Get("data") == "1", triggerOf(r))
			return
		}
	}
	if len(parts) == 2 && parts[1] == "icon" {
		switch r.Method {
		case http.MethodGet:
			s.stackIcon(w, r, parts[0])
		case http.MethodPut:
			s.stackIconPut(w, r, parts[0])
		case http.MethodDelete:
			s.stackIconDelete(w, r, parts[0])
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}
	if r.Method == http.MethodGet && len(parts) == 2 {
		switch parts[1] {
		case "update-check":
			s.stackUpdateCheck(w, parts[0])
			return
		case "changes":
			s.stackChanges(w, r, parts[0])
			return
		case "exec":
			s.stackExec(w, r, parts[0])
			return
		case "shells":
			s.stackShellsGet(w, r, parts[0])
			return
		case "logs":
			s.stackLogs(w, r, parts[0])
			return
		case "output":
			s.stackOutput(w, parts[0])
			return
		case "history":
			s.stackHistory(w, r, parts[0])
			return
		case "restore-points":
			s.stackRestorePoints(w, r, parts[0])
			return
		case "migrate-dataset":
			s.stackMigrateDatasetPreview(w, r, parts[0])
			return
		case "delete-preview":
			s.stackDeletePreview(w, parts[0])
			return
		case "login":
			s.stackLogin(w, r, parts[0])
			return
		case "packages":
			s.stackJailPackagesGet(w, r, parts[0])
			return
		case "services":
			s.stackJailServicesGet(w, r, parts[0])
			return
		}
	}
	if len(parts) == 3 && parts[1] == "restore-points" && parts[2] == "policy" && r.Method == http.MethodPost {
		s.stackRestorePointPolicy(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "notices" && parts[2] == "dismiss" && r.Method == http.MethodPost {
		s.stackDismissNotice(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "hints" && parts[2] == "dismiss" && r.Method == http.MethodPost {
		s.stackDismissHint(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "kept" && parts[2] == "restore" && r.Method == http.MethodPost {
		s.stackKeptRestore(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "kept" && (r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
		s.stackKeptManage(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "shells" && r.Method == http.MethodDelete {
		s.stackShellsDelete(w, r, parts[0], "")
		return
	}
	if len(parts) == 3 && parts[1] == "shells" && r.Method == http.MethodDelete {
		s.stackShellsDelete(w, r, parts[0], parts[2])
		return
	}
	if len(parts) == 3 && parts[1] == "shells" && r.Method == http.MethodPatch {
		s.stackShellsPatch(w, r, parts[0], parts[2])
		return
	}
	if len(parts) == 2 && parts[1] == "snapshots" && (r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
		s.stackSnapshots(w, r, parts[0])
		return
	}
	if len(parts) != 2 || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	name, action := parts[0], parts[1]
	switch action {
	case "save", "up", "restart", "recreate", "update", "apply":
		if why := switchBusy(); why != "" {
			http.Error(w, why, http.StatusConflict)
			return
		}
	}
	switch action {
	case "save":
		s.stackSave(w, r, name)
	case "set-tag":
		s.stackSetTag(w, r, name)
	case "group":
		s.stackGroup(w, r, name)
	case "rename":
		s.stackRename(w, r, name)
	case "policy":
		s.stackPolicy(w, r, name)
	case "auto-rollback":
		s.stackAutoRollback(w, r, name)
	case "restart-policy":
		s.stackRestart(w, r, name)
	case "recovery-policy":
		s.stackRecovery(w, r, name)
	case "gpu":
		s.stackGPU(w, r, name)
	case "rollback":
		s.stackRollback(w, r, name)
	case "packages":
		s.stackJailPackagesPost(w, r, name)
	case "services":
		s.stackJailServicesPost(w, r, name)
	case "restore":
		s.stackRestore(w, r, name)
	case "migrate-dataset":
		s.stackMigrateDataset(w, r, name)
	case "unpin":
		s.stackUnpin(w, r, name)
	case "login":
		s.stackLoginSet(w, r, name)
	case "dismiss-failure":
		s.stackDismissFailure(w, name)
	default:
		s.stackLifecycle(w, r, name, action)
	}
}

// stackDetail returns the full stack (compose, env, state) plus live container
// status. The list endpoint omits compose content, so the editor fetches it
// here; status is included so a deep-link/refresh doesn't render "unknown".
func (s *server) stackDetail(w http.ResponseWriter, r *http.Request, name string) {
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}
	status := s.live.get(s.backendFor(st), st, statusWait)
	s.health.observeContainers(st.Name, &status, time.Now())
	w.Header().Set("Content-Type", "application/json")
	// appjail never reads compose.yaml for networking, so for a director stack
	// the compose's networks: block is a wish and the director is the fact.
	// Reporting the wish showed four interfaces for a jail that had one.
	atts := composepkg.AttachedNetworks(st.Compose)
	if st.Director != "" {
		atts = directorAttachmentsWithCompose(st.Director, st.Compose)
	} else {
		nameIfaces(atts)
	}
	svcs := stackServices(st, status)
	be := s.backendFor(st)
	linuxCompat := s.isStackLinuxCompat(st)
	applyJailInterfaces(be, st, linuxCompat, atts, svcs)
	s.markSELinux(svcs)
	attachJailStorage(r.Context(), be, st, svcs)
	net, ip, mac := "", "", ""
	own := false
	if len(atts) > 0 {
		net, ip, mac = atts[0].Network, atts[0].IP, atts[0].MAC
		own = ownAddress(net)
	}
	composeErr := ""
	if st.Director == "" && (st.State == nil || !st.State.PersistentJail || strings.TrimSpace(st.Compose) != "") {
		if cerr := composepkg.ValidateYAML(st.Compose); cerr != nil {
			composeErr = cerr.Error()
		}
	}
	json.NewEncoder(w).Encode(stackWithStatus{
		Stack: st, Status: status, ComposeHash: composeHash(st), ComposeError: composeErr, Network: net, NetworkIP: ip, NetworkMAC: mac,
		Networks: atts, OwnAddress: own, Services: svcs, LinkHost: linkHost(svcs, ownAddress), Busy: busyWith(st.Name),
		// A stack on a mode has no attachments, which on its own is
		// indistinguishable from one on the bridge publishing ports.
		NetworkMode:     composepkg.NetworkMode(st.Compose),
		NoNamedNetworks: composepkg.NoNamedNetworks(st.Compose),
		// What it was on before the mode, so the picker can offer it back
		// rather than making the user retype addresses that are still here.
		StashedNetworks: composepkg.StashedNetworks(st.Compose),
		Restart:         s.restartViewOf(st, loadSettings(s.fjordRoot)),
		Recovery:        s.recoveryViewOf(st),
		LinuxCompat:     s.isStackLinuxCompat(st),
		GPU:             s.stackGPUView(r.Context(), st),
	})
}

// stackDelete stops the stack's containers, then removes its stack dir.
// Bind-mounted container data is untouched. If containers survive the
// teardown (Down streams its errors rather than returning them), the delete
// is refused: removing the dir would orphan running containers that fjord
// could no longer see or stop.
// With data, the stack's own app-data folders go too -- worked out here
// again from the stack (planDelete), never taken from the request, so no
// client can name a path to remove. They go before the stack itself: if one
// cannot be removed, the stack is still there to retry from.
func (s *server) stackDelete(w http.ResponseWriter, name string, data bool, trigger string) {
	unlock, ok := lockStackAs(name, "deleting")
	if !ok {
		http.Error(w, anotherOperation(name), http.StatusConflict)
		return
	}
	defer unlock()
	if code, msg := s.removeStack(name, data, trigger); code != 0 {
		http.Error(w, msg, code)
		return
	}
	s.forgetNamesAfterDelete(name)
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"deleted"}`))
}

// desiredDeleting marks a stack whose delete has begun. A fjordd restart
// part way through used to leave it "running", and start-on-boot brought it
// back up; startOnBoot finishes the delete instead.
const desiredDeleting = "deleting"

// removeStack tears a stack down and removes it, with its app data when data
// is set. The caller holds the stack's lock. Returns an HTTP status and
// message on failure, 0 when it is gone.
func (s *server) removeStack(name string, data bool, trigger string) (int, string) {
	code, msg := s.removeStackNow(name, data)
	if code != http.StatusNotFound {
		s.writeHistory(name, newNote(history.Delete, trigger), code != 0, msg)
	}
	return code, msg
}

func (s *server) removeStackNow(name string, data bool) (int, string) {
	var be engine.Backend
	defer func() { s.invalidateDiskUsage(be) }()
	var left []keptRecord // the data this delete leaves on disk
	if st, err := s.manager.Get(name); err == nil {
		if err := s.manager.SetDesiredState(name, desiredDeleting); err != nil {
			log.Printf("delete %s: record deleting: %v", name, err)
		}
		// Not deleted after all: it is down, so it stays down.
		keep := func() {
			if err := s.manager.SetDesiredState(name, "stopped"); err != nil {
				log.Printf("delete %s: record stopped: %v", name, err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		// A stack whose state.json is missing or corrupt has no bound engine.
		// Infer the matching engine from the stack's files on disk (director ->
		// appjail, compose -> podman, else host default) rather than trapping
		// Delete behind "no container engine is available", while still
		// refusing to delete a stack whose bound engine is genuinely missing.
		var backendsToCheck []engine.Backend
		if st.EngineName() == "" {
			guess := s.defaultEngine()
			if st.Director != "" && st.Compose == "" {
				guess = "appjail"
			} else if st.Compose != "" {
				if _, ok := s.backend("podman"); ok {
					guess = "podman"
				}
			}
			if b, ok := s.backend(guess); ok {
				be = b
				backendsToCheck = []engine.Backend{b}
			}
		} else {
			be = s.backendFor(st)
			backendsToCheck = []engine.Backend{be}
		}
		if !data {
			// Before the teardown: the version is read from the image it runs.
			left = s.keptDataOf(ctx, st)
		}
		closeShellsForStack(name)
		for _, b := range backendsToCheck {
			if st.State != nil && st.State.PersistentJail {
				if pj, ok := b.(engine.PersistentJailer); ok {
					var buf strings.Builder
					if err := pj.DestroyJail(ctx, st.Name, &buf); err != nil {
						low := strings.ToLower(buf.String() + " " + err.Error())
						if !strings.Contains(low, "no such") && !strings.Contains(low, "not found") && !strings.Contains(low, "cannot be found") {
							keep()
							return http.StatusConflict, "not deleted: failed to destroy jail (" + err.Error() + ")."
						}
					}
					continue
				}
			}
			if stream, err := b.Down(ctx, st); err == nil {
				io.Copy(io.Discard, stream) // block until teardown finishes
				stream.Close()
			}
		}
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer checkCancel()
		var alive []string
		for _, b := range backendsToCheck {
			status, err := b.Status(checkCtx, st)
			if err != nil || checkCtx.Err() != nil || status.State == "unknown" {
				keep()
				why := "engine status is unknown"
				if err != nil {
					why = err.Error()
				} else if checkCtx.Err() != nil {
					why = checkCtx.Err().Error()
				}
				return http.StatusConflict, "not deleted: could not verify that containers are stopped (" + why + "). Check Output/Logs, stop them, then delete again."
			}
			for _, c := range status.Containers {
				if c.State != "stopped" && c.State != "" {
					alive = append(alive, c.Name+" ("+c.State+")")
				}
			}
		}
		if len(alive) > 0 {
			keep()
			return http.StatusConflict, "not deleted: containers are still up after the stop attempt -- " + strings.Join(alive, ", ") + ". Check Output/Logs, stop them, then delete again."
		}
		if data {
			// Destroy kept copies FIRST because they are clones of snapshots
			// on the live dataset; destroying the live dataset first would fail.
			if keptCopies, kerr := dataset.ListKept(ctx, name); kerr == nil {
				for _, kc := range keptCopies {
					if _, derr := dataset.DestroyKept(ctx, kc.Dataset, name); derr != nil {
						keep()
						return 500, "not deleted: kept copy " + kc.Dataset + ": " + derr.Error() + " -- the stack is stopped and still listed"
					}
					log.Printf("delete %s: destroyed kept copy %s", name, kc.Dataset)
				}
			}
			for _, d := range s.planDelete(ctx, st).AppData {
				if d.Dataset != "" {
					// Only a dataset fjord made, with nothing in it someone
					// else made (dataset.Owned).
					if err := dataset.Destroy(ctx, d.Dataset, path.Base(d.Dataset)); err != nil {
						keep()
						return 500, "not deleted: " + err.Error() + " -- the stack is stopped and still listed"
					}
					log.Printf("delete %s: destroyed its dataset %s", name, d.Dataset)
					continue
				}
				if err := os.RemoveAll(d.Path); err != nil {
					keep()
					return 500, "not deleted: could not remove its app data " + d.Path + ": " + err.Error() +
						" -- the stack is stopped and still listed; fix that and delete again"
				}
				log.Printf("delete %s: removed app data %s", name, d.Path)
			}
			// Its secrets went with the data when they were kept in it; kept
			// apart now (review 1.4), they go when its folder does.
			for _, loc := range s.appDataLocations() {
				dir := filepath.Join(loc, name)
				if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
					os.Remove(secretsPath(s.fjordRoot, dir))
				}
			}
		}
	}
	if err := s.manager.Delete(name); err != nil {
		if os.IsNotExist(err) {
			return 404, "Stack not found"
		}
		return 500, err.Error()
	}
	log.Printf("delete %s", name)
	s.rememberKeptData(left)
	if be != nil {
		s.dropPrivateNetwork(be, name)
	}
	s.fleet.forget(name) // no lingering "update available" for a gone stack
	return 0, ""
}

// stackRename sets a stack's display name -- an instant metadata edit. The
// stack's identity (dir, compose project, containers, volumes) is the id and
// never changes, so nothing is stopped or recreated.
func (s *server) stackRename(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		NewName string `json:"newName"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", 400)
		return
	}
	if !stack.ValidDisplayName(req.NewName) {
		http.Error(w, "invalid name: letters, digits, spaces, '.', '_' and '-' only (max 64)", 400)
		return
	}
	if _, err := s.manager.Get(id); err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}
	if err := s.manager.SetDisplayName(id, req.NewName); err != nil {
		http.Error(w, "rename: "+err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "renamed", "displayName": req.NewName})
}

// stackUpdateCheck reports whether the stack's images are behind the registry.
func (s *server) stackUpdateCheck(w http.ResponseWriter, name string) {
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	status := updates.Check(ctx, s.backendFor(st), s.updateServices(ctx, st), s.schemeFor)
	s.markCandidates(status)
	status = s.applyAutoHold(ctx, st.State, status)
	s.fleet.put(name, status) // the list's badge agrees with the stack page
	w.Header().Set("Content-Type", "application/json")
	// perService: whether Update can take just the services that changed, so
	// the panel offers that rather than a whole-stack recreate.
	// pinServices: whether a service can be moved to a version or rolled
	// back on its own.
	// restartsWith: what depends on each service, so the panel can say an
	// update of the database restarts the server too (it has to; see
	// composepkg.WithDependents).
	caps := s.backendFor(st).Capabilities()
	restarts := map[string][]string{}
	for _, sv := range status.Services {
		if !caps.UpdateDependents {
			break
		}
		if more := composepkg.WithDependents(st.Compose, []string{sv.Service}); len(more) > 1 {
			restarts[sv.Service] = slices.DeleteFunc(more, func(n string) bool { return n == sv.Service })
		}
	}
	// rollback: services whose last update can be undone -- a recorded
	// earlier image that is not what the service runs now.
	type rollbackTo struct {
		Ref string `json:"ref"`
		At  string `json:"at"`
	}
	rollback := map[string]rollbackTo{}
	if state, _ := s.manager.LoadState(name); state != nil && caps.PinServices {
		for _, sv := range status.Services {
			if rb, ok := state.Rollback[sv.Service]; ok && sv.Running != "" && sv.Running != rb.Digest {
				rollback[sv.Service] = rollbackTo{rb.Ref, rb.At}
			}
		}
	}
	json.NewEncoder(w).Encode(struct {
		updates.Status
		PerService   bool                  `json:"perService"`
		PinServices  bool                  `json:"pinServices"`
		RestartsWith map[string][]string   `json:"restartsWith,omitempty"`
		Rollback     map[string]rollbackTo `json:"rollback,omitempty"`
	}{status, caps.UpdateServices, caps.PinServices, restarts, rollback})
}

// stackChanges says what updating one service would change:
// GET .../changes?service=<name>. The running image is compared with what the
// update would install -- the tag's current image, or the newer version's
// when the service is behind by one -- using what each image says about
// itself in the registry. Nothing is pulled.
func (s *server) stackChanges(w http.ResponseWriter, r *http.Request, name string) {
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}
	want := r.URL.Query().Get("service")
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	var sv *updates.Service
	for _, c := range s.updateServices(ctx, st) {
		if c.Name == want {
			sv = &c
			break
		}
	}
	if sv == nil {
		http.Error(w, fmt.Sprintf("%s has no service %q", name, want), 400)
		return
	}
	c, err := s.classifyService(ctx, st, *sv)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		sbom.Diff
		Class updates.Class `json:"class"`
		// Auto is what auto-update does with this, under the stack's policy.
		Auto updates.Verdict `json:"auto"`
	}{c.Diff, c.Class, s.verdict(st, sv.Name, sv.Image, c.Class, c.Key)})
}

// platformOf is this host's manifest inside an index, or the digest itself
// when it names a single manifest.
func platformOf(ctx context.Context, image, digest string) string {
	if p, err := registry.PlatformDigest(ctx, image, digest); err == nil && p != "" {
		return p
	}
	return digest
}

// stackLogs streams container logs: GET .../logs?tail=200&follow=1. Uses the
// request context so a client disconnect kills the log process (important for
// follow, which otherwise never exits).
func (s *server) stackLogs(w http.ResponseWriter, r *http.Request, name string) {
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}
	tail := 200
	if t := r.URL.Query().Get("tail"); t != "" {
		if n, e := strconv.Atoi(t); e == nil {
			tail = n
		}
	}
	stream, err := s.backendFor(st).Logs(r.Context(), st, tail, r.URL.Query().Get("follow") == "1", r.URL.Query()["container"])
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	streamOutput(w, stream)
}

// stackSave persists edited compose/.env, optionally attaching a macvlan
// network so the stack gets its own IP.
func (s *server) stackSave(w http.ResponseWriter, r *http.Request, name string) {
	var payload saveRequest
	if err := decodeNonNullJSON(r.Body, &payload); err != nil {
		http.Error(w, "Invalid JSON payload", 400)
		return
	}
	existingPre, existingPreErr := s.manager.Get(name)
	isDirector := (existingPreErr == nil && existingPre.Director != "") ||
		(existingPreErr != nil && payload.Engine == "appjail" && payload.Director != "")
	if !isDirector || strings.TrimSpace(payload.Compose) != "" {
		if err := composepkg.ValidateYAML(payload.Compose); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
	}
	// fjord writes the compose itself -- a rollback pins an image, a version
	// change retags one, unpin restores one -- while the editor may still hold
	// the copy it loaded. Saving that copy put the old image straight back:
	// a rollback of zensical was undone by two Saves during its health watch.
	// So a save must say which version it edited, and a stale one is refused.
	// Checked here, before the slow part, and again as it writes (below).
	if payload.BaseHash != "" {
		existing, err := s.manager.Get(name)
		if err != nil || composeHash(existing) != payload.BaseHash {
			w.Header().Set("X-Fjord-Conflict", "stale")
			replyErr(w, changedSinceOpened(name))
			return
		}
	}
	// A top-level `name:` would make podman-compose label containers with it
	// instead of the stack id, hiding them from status/logs/delete -- the
	// same strip the catalog install path applies.
	composeYAML := composepkg.DropTopLevelKey(payload.Compose, "name")
	// The built-ins are states, not networks to attach to: "bridge" is what a
	// stack gets by asking for nothing, "none" is no network at all.
	// A per-service answer is the whole answer and is read BEFORE the
	// stack-wide built-ins. Read the other way, a stack sitting on "host" had
	// HostNetwork() re-apply host to every service and throw the table away --
	// the same trap the install path had, which is why the shape is the same.
	perSvcSave := len(payload.Networks) > 0 || len(payload.NetworkModes) > 0
	if !perSvcSave && payload.Network == composepkg.None {
		disabled, err := composepkg.DisableNetwork(composeYAML)
		if err != nil {
			http.Error(w, "disable network: "+err.Error(), 400)
			return
		}
		composeYAML = disabled
	} else if !perSvcSave && payload.Network == composepkg.Host {
		hosted, err := composepkg.HostNetwork(composeYAML)
		if err != nil {
			http.Error(w, "host network: "+err.Error(), 400)
			return
		}
		composeYAML = hosted
	} else if !perSvcSave && (payload.Network == composepkg.Bridge ||
		(payload.Networks != nil && len(payload.Networks) == 0)) {
		// An explicit empty list, or "bridge": back to publishing on the host.
		detached, err := composepkg.DetachNetworks(composeYAML)
		if err != nil {
			http.Error(w, "network detach: "+err.Error(), 400)
			return
		}
		composeYAML = detached
	} else if atts := payload.attachments(); len(atts) > 0 || len(payload.NetworkModes) > 0 {
		eng := payload.Engine
		if eng == "" {
			if existing, err := s.manager.Get(name); err == nil {
				eng = existing.EngineName()
			}
		}
		// "private" is a spec, not a name: it means this stack's own segment,
		// which may not exist yet. Same resolution the install path does, so
		// picking it here and picking it there mean the same thing.
		var svcNames []string
		for _, svc := range composepkg.ParseServices(composeYAML, envMap(payload.Env)) {
			svcNames = append(svcNames, svc.Name)
		}
		resolved, modes, planErr := planServiceNetworks(r.Context(), nil, atts, svcNames,
			func() (string, error) { return s.ensurePrivateNetwork(r.Context(), eng, name) })
		if planErr != nil {
			http.Error(w, "network: "+planErr.Error(), 400)
			return
		}
		atts = resolved
		for svc, m := range payload.NetworkModes {
			modes[svc] = m
		}
		for _, a := range atts {
			if msg := s.networkUnusable(r.Context(), eng, a.Network); msg != "" {
				http.Error(w, msg, 400)
				return
			}
		}
		if msg := attachmentsUnusable(atts, s.engineNetworks(r.Context(), eng)); msg != "" {
			http.Error(w, msg, 400)
			return
		}
		if msg := bridgeMixUnsupported(eng, atts); msg != "" {
			http.Error(w, msg, 400)
			return
		}
		if len(atts) > 0 {
			injected, err := composepkg.InjectNetworks(composeYAML, atts)
			if err != nil {
				http.Error(w, "network attach: "+err.Error(), 400)
				return
			}
			composeYAML = injected
		}
		// Modes after: InjectNetworks clears the mode of anything it attaches,
		// so setting them first would undo the ones meant to stay.
		if len(modes) > 0 {
			moded, err := composepkg.SetServiceModes(composeYAML, modes)
			if err != nil {
				http.Error(w, "network mode: "+err.Error(), 400)
				return
			}
			composeYAML = moded
		}
		republished, err := composepkg.RepublishPorts(composeYAML, hostOnlyServices(atts, s.hostOnlyNetworks(r.Context(), eng, s.stackPrivateNetwork(name))))
		if err != nil {
			http.Error(w, "network: "+err.Error(), 400)
			return
		}
		composeYAML = republished
		// The parts can no longer find each other at localhost once they hold
		// separate addresses. Install rewrites these; save did not, so moving
		// a stack off the host's stack left DB_HOSTNAME=localhost and the app
		// came up unable to reach its own database.
		nameOf := func(svc string) string { return svc }
		if eng == "appjail" {
			nameOf = func(svc string) string { return directorJailName(name, svc) }
		}
		payload.Env = rewriteHostnames(payload.Env, s.appHostnames(r.Context(), name), atts, modes, nameOf)
	}
	// A director stack's networking is the director's, and nothing was
	// regenerating it on save: the Resources tab edited a compose appjail does
	// not read, so four networks on screen stayed one epair in the jail. Only
	// the install path ever called the generator.
	directorYML := ""
	if existing, err := s.manager.Get(name); err == nil && existing.Director != "" {
		directorYML = existing.Director
		if payload.Director != "" {
			directorYML = payload.Director
		}
		switch {
		case payload.Network == composepkg.None:
			// Not a director option -- the absence of one.
			directorYML, err = disableDirectorNetworks(directorYML)
		case payload.Network == composepkg.Host:
			var modes map[string]string
			if modes, err = allHost(directorYML); err == nil {
				directorYML, err = setDirectorModes(directorYML, modes)
			}
		case payload.Network == composepkg.Bridge || (payload.Networks != nil && len(payload.Networks) == 0):
			directorYML, err = clearDirectorNetworks(directorYML)
		case len(payload.attachments()) > 0:
			directorYML, err = setDirectorNetworks(r.Context(), directorYML, name, payload.attachments())
		}
		// Built-ins picked per service, after the attachments as install does:
		// written only into the compose, a service set to host here stayed on
		// whatever the director said.
		if err == nil && len(payload.NetworkModes) > 0 {
			directorYML, err = setDirectorModes(directorYML, payload.NetworkModes)
		}
		if err == nil {
			directorYML, err = retargetVnetTemplates(directorYML)
		}
		// Back on appjail's own network, a service publishes its ports again.
		if err == nil {
			directorYML, err = restoreExpose(directorYML, composeYAML)
		}
		if err == nil {
			directorYML, err = setDirectorResolv(r.Context(), directorYML, existing.Dir)
		}
		if err != nil {
			http.Error(w, "network attach: "+err.Error(), 400)
			return
		}
	}

	if payload.Volume != "" {
		attached, err := composepkg.AttachVolume(composeYAML, composepkg.FirstService, payload.Volume, payload.VolumePath, composepkg.WithReadOnly(nil, payload.VolumeRO))
		if err != nil {
			http.Error(w, "volume attach: "+err.Error(), 400)
			return
		}
		composeYAML = attached
	}
	if !isDirector && strings.TrimSpace(composeYAML) != "" {
		saveEng := payload.Engine
		if existingPreErr == nil && existingPre.EngineName() != "" {
			saveEng = existingPre.EngineName()
		}
		if saveEng == "" {
			saveEng = s.defaultEngine()
		}
		composeYAML = s.ensureLinuxPlatforms(r.Context(), composeYAML, envMap(payload.Env), saveEng)
	}
	// If it's a new stack it might not exist on disk yet; use the payload.
	st := &stack.Stack{Name: name, Compose: composeYAML, Env: payload.Env}
	created := false
	var oldCompose, oldEnv, oldDirector, oldMakejail string
	base := payload.BaseHash // what this save edited; else what it read here
	if existing, err := s.manager.Get(name); err == nil {
		oldCompose, oldEnv, oldDirector, oldMakejail = existing.Compose, existing.Env, existing.Director, existing.Makejail
		if base == "" {
			base = composeHash(existing)
		}
		existing.Compose = composeYAML
		existing.Env = payload.Env
		if existing.Director != "" {
			if directorYML != "" {
				existing.Director = directorYML
			} else if payload.Director != "" {
				existing.Director = payload.Director
			}
			if payload.Makejail != "" {
				existing.Makejail = payload.Makejail
			}
		}
		st = existing
	} else {
		if base != "" {
			w.Header().Set("X-Fjord-Conflict", "stale")
			replyErr(w, changedSinceOpened(name))
			return
		}
		created = true
		// A new native appjail stack is director + Makejail, no compose.
		if payload.Engine == "appjail" && payload.Director != "" {
			if _, ok := s.backend("appjail"); !ok {
				http.Error(w, "the appjail engine is not available on this host", 400)
				return
			}
			if need := servicesWithoutMakejail(payload.Director); strings.TrimSpace(payload.Makejail) == "" && len(need) > 0 {
				http.Error(w, strings.Join(need, ", ")+" names no makejail: of its own, so it builds from this stack's "+
					"Makejail -- write one, or give each service a makejail: (e.g. gh+AppJail-makejails/<app>)", 400)
				return
			}
			st.Director, st.Makejail = payload.Director, payload.Makejail
		}
	}
	// Refused here for addresses held by another RUNNING stack; stopped stacks
	// sharing the IP produce a non-blocking warning so migrating an IP from a
	// stopped fallback stack works cleanly.
	blockingClashes, stoppedAddrWarns := splitClashes(st, s.takenAddresses(r.Context(), st.Name), fixOnStackPage)
	if len(blockingClashes) > 0 {
		http.Error(w, "not saved: "+strings.Join(blockingClashes, "; "), 409)
		return
	}
	stackDir := st.Dir
	if stackDir == "" && s.stacksDir != "" {
		stackDir = filepath.Join(s.stacksDir, name)
	}
	prevSpec := elevatedSpec{Compose: oldCompose, Env: parseCapabilityEnv(oldEnv), Director: oldDirector, Makejail: oldMakejail, StackDir: stackDir}
	nextSpec := elevatedSpec{Compose: st.Compose, Env: parseCapabilityEnv(st.Env), Director: st.Director, Makejail: st.Makejail, StackDir: stackDir}
	if added := newElevatedCapabilities(prevSpec, nextSpec, s.elevatedCapConfig()); len(added) > 0 {
		if !s.requireStepUp(w, r) {
			return
		}
	}
	save := s.manager.Save
	if !created {
		// The address check and the network plan above take time; a rollback,
		// version change or restart policy written meanwhile is not undone.
		save = func(st *stack.Stack) error {
			return s.manager.Replace(st, func(cur *stack.Stack) error {
				if composeHash(cur) != base {
					return changedSinceOpened(name)
				}
				return nil
			})
		}
	}
	if err := save(st); err != nil {
		if errors.Is(err, stack.ErrDeleting) {
			err = httpError{http.StatusConflict, name + " is being deleted; not saved"}
		} else if strings.Contains(err.Error(), "since you opened it") {
			w.Header().Set("X-Fjord-Conflict", "stale")
		}
		replyErr(w, err)
		return
	}
	// Save has just written the director; the templates it references need
	// their networked variants next to it. Done here rather than only at
	// install so a stack installed before this existed gets them the first
	// time it is saved -- which is the save that puts it on a network.
	if st.Director != "" && st.Dir != "" {
		if err := ensureNetTemplates(st.Dir, st.Director); err != nil {
			http.Error(w, "jail templates: "+err.Error(), 500)
			return
		}
	}
	if created {
		eng := payload.Engine
		if eng == "" {
			eng = s.defaultEngine()
		}
		log.Printf("create %s (%s, director=%v)", name, eng, st.Director != "")
	} else {
		log.Printf("save %s", name)
	}
	// Record installed/updated timestamps; leaves desired_state alone.
	if err := s.manager.EnsureState(name); err != nil {
		log.Printf("save %s: persist state: %v", name, err)
	}
	// What this Save changed, for the next start or Apply to recreate.
	if !created {
		changed := composepkg.ChangedServices(oldCompose, envMap(oldEnv), st.Compose, st.EnvMap())
		if st.Director != "" {
			changed = changedDirectorServices(oldDirector, oldEnv, oldMakejail, st.Director, st.Env, st.Makejail, changed)
		}
		s.recordPending(name, changed)
	}
	// Bind a new stack to its chosen engine, or the default when none was
	// named. Existing stacks keep theirs -- switching runtimes is a recreate,
	// not an edit. Left unbound, nothing maps "" to an engine: every start
	// failed with "no container engine is available on this host".
	if eng := cmp.Or(payload.Engine, s.defaultEngine()); created && eng != "" {
		if _, ok := s.backend(eng); !ok {
			http.Error(w, "unknown engine "+eng, 400)
			return
		}
		if err := s.manager.SetEngine(name, eng); err != nil {
			log.Printf("save %s: set engine: %v", name, err)
		}
	}
	if created && strings.TrimSpace(payload.DisplayName) != "" {
		if err := s.manager.SetDisplayName(name, payload.DisplayName); err != nil {
			log.Printf("save %s: set display name: %v", name, err)
		}
	}
	hash := ""
	if saved, err := s.manager.Get(name); err == nil {
		hash = composeHash(saved)
	}
	w.Header().Set("Content-Type", "application/json")
	resp := map[string]any{"status": "saved", "composeHash": hash}
	var allWarnings []string
	allWarnings = append(allWarnings, stoppedAddrWarns...)
	if oldEnv != "" {
		if st, err := s.manager.Get(name); err == nil {
			secrets := s.secretVars(r.Context(), st)
			var baseline map[string]string
			if len(secrets) > 0 {
				s.manager.UpdateState(name, func(state *stack.State) *stack.State {
					if state == nil {
						return nil
					}
					baseline = secretBaseline(state.SecretSums, envMap(oldEnv), secrets)
					state.SecretSums = baseline
					return state
				})
			}
			hasRun := len(s.live.get(s.backendFor(st), st, statusWait).Containers) > 0
			if warns := secretChangeWarnings(baseline, st.EnvMap(), secrets, hasRun); len(warns) > 0 {
				allWarnings = append(allWarnings, warns...)
			}
		}
	}
	if len(allWarnings) > 0 {
		resp["warnings"] = allWarnings
	}
	json.NewEncoder(w).Encode(resp)
}

// composeHash identifies what a stack's runtime spec says: the compose, and
// the director spec when there is one (a rollback can rewrite either).
// changedSinceOpened refuses a save whose base is not the stack on disk.
func changedSinceOpened(name string) httpError {
	return httpError{http.StatusConflict, name + "'s compose changed on the server since you opened it (a rollback, " +
		"version change or another tab). Reload to see it -- copy your edits first, reloading replaces them."}
}

func composeHash(st *stack.Stack) string {
	sum := sha256.Sum256([]byte(st.Compose + "\x00" + st.Director + "\x00" + st.Env))
	return hex.EncodeToString(sum[:8])
}

// stackSetTag rewrites the stack's image ref -- change train/version and/or
// pin to an exact digest. pin=true freezes each service image to the digest
// its tag resolves to now ("repo:tag" -> "repo:tag@sha256:..."), so a later
// tag move can't change what's deployed. SetImageTag drops any existing
// @digest first, so pin=false (or omitted) unpins. The UI redeploys afterward
// only when the version actually changed. With service set, only that
// service's image moves -- how a multi-image stack takes a new version.
// With update, the daemon then updates the stack (update_services names a
// part of it) as one job under one lock: the page used to call update
// after this answered, and a page gone between the two left the compose
// naming a version the stack did not run. A busy stack is refused before
// the compose is touched, for the same reason.
func (s *server) stackSetTag(w http.ResponseWriter, r *http.Request, name string) {
	var body struct {
		Tag            string   `json:"tag"`
		Pin            bool     `json:"pin"`
		Service        string   `json:"service"`
		Update         bool     `json:"update"`
		UpdateServices []string `json:"update_services"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Tag == "" {
		http.Error(w, "tag required", 400)
		return
	}
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}
	// The response once the ref is written: the update started, or not asked.
	done := func() {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	}
	if body.Update {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if err := knownServices(st, body.UpdateServices, s.engineServices(ctx, st)); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		unlock, ok := lockStackAs(name, "update")
		if !ok {
			http.Error(w, anotherOperation(name), http.StatusConflict)
			return
		}
		started := false
		defer func() {
			if !started {
				unlock()
			}
		}()
		done = func() {
			started = true
			s.updateDetached(name, unlock, body.UpdateServices, triggerOf(r))
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"status":"ok","updating":true}`))
		}
	}
	if body.Service != "" {
		// A director service the compose does not name -- bundles call a
		// sidecar authelia-redis where the compose says redis, and the page
		// lists the director's names: its version goes to the director.
		if st.Director != "" && composeImage(st.Compose, body.Service) == "" {
			orig := *st
			if err := s.directorSetTag(r.Context(), st, body.Service, body.Tag, body.Pin); err != nil {
				replyErr(w, err)
				return
			}
			s.recordRollback(r.Context(), &orig, []string{body.Service})
			s.clearAutoHold(name, []string{body.Service})
			s.fleet.forget(name)
			done()
			return
		}
		if why := s.noBuildForRetagOn(r.Context(), st.Compose, body.Service, body.Tag, st.EngineName()); why != "" {
			http.Error(w, why, http.StatusConflict)
			return
		}
		newCompose, newEnv, err := retag(st.Compose, st.Env, body.Service, body.Tag)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		newCompose = s.ensureLinuxPlatforms(r.Context(), newCompose, envMap(newEnv), st.EngineName())
		if body.Pin {
			// This service only: PinImageDigests would freeze every image.
			if newCompose, err = pinService(newCompose, body.Service, envMap(newEnv)); err != nil {
				http.Error(w, err.Error(), 502)
				return
			}
		}
		if _, err := s.manager.Update(name, func(fresh *stack.Stack) error {
			if err := unchangedSince(fresh, st); err != nil {
				return err
			}
			fresh.Compose, fresh.Env = newCompose, newEnv
			// And where appjail reads it: the service's from:, or the
			// Makejail's tag argument, pin included.
			if err := directorFollowsCompose(fresh, []string{body.Service}); err != nil {
				return httpError{400, "director: " + err.Error()}
			}
			return nil
		}); err != nil {
			replyErr(w, err)
			return
		}
		s.recordRollback(r.Context(), st, []string{body.Service})
		s.clearAutoHold(name, []string{body.Service})
		s.fleet.forget(name)
		done()
		return
	}
	// SetImageTag rewrites EVERY service image -- correct for single-image
	// stacks, destructive for multi-image ones (it would retag the db/redis
	// to an app version). Those name the service.
	if images, _ := composepkg.ServiceImages(st.Compose); len(images) > 1 {
		http.Error(w, "multi-service stack: name the service to retag", 400)
		return
	}
	if why := s.noBuildForRetagOn(r.Context(), st.Compose, "", body.Tag, st.EngineName()); why != "" {
		http.Error(w, why, http.StatusConflict)
		return
	}
	newCompose, newEnv, err := retag(st.Compose, st.Env, "", body.Tag)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	newCompose = s.ensureLinuxPlatforms(r.Context(), newCompose, envMap(newEnv), st.EngineName())
	if body.Pin {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		env := envMap(newEnv)
		newCompose, err = composepkg.PinImageDigests(newCompose, func(ref string) (string, error) {
			return registry.Digest(ctx, composepkg.ExpandEnv(ref, env))
		})
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
	}
	if _, err := s.manager.Update(name, func(fresh *stack.Stack) error {
		if err := unchangedSince(fresh, st); err != nil {
			return err
		}
		fresh.Compose, fresh.Env = newCompose, newEnv
		// And where appjail will read it. Setting only the compose left the
		// jail on whatever ${tag} defaults to, so the version on screen and
		// the version running were different numbers. A pin goes along: the
		// digest, not just the tag.
		if err := directorFollowsCompose(fresh, nil); err != nil {
			return httpError{400, "director: " + err.Error()}
		}
		return nil
	}); err != nil {
		replyErr(w, err)
		return
	}
	s.recordRollback(r.Context(), st, nil)
	s.clearAutoHold(name, nil)
	s.fleet.forget(name)
	done()
}

// retag moves a service (every service when none is named) to tag: in the
// compose when the tag is written there, in .env when the image takes its
// tag from a variable ("${IMMICH_TAG:-latest}"). Rewriting the compose for
// the latter cut the reference at the colon inside the braces and left immich
// with "${IMMICH_TAG:3.2.2".
func retag(composeYAML, env, service, tag string) (string, string, error) {
	images, err := composepkg.ServiceImageList(composeYAML)
	if err != nil {
		return "", "", err
	}
	found := false
	for _, im := range images {
		if service != "" && im.Service != service {
			continue
		}
		found = true
		if name, isVar := composepkg.ImageTagVar(im.Image); isVar {
			env = upsertEnv(env, name, tag)
			continue
		}
		if service != "" {
			composeYAML, err = composepkg.SetServiceTag(composeYAML, im.Service, tag)
		} else {
			composeYAML, err = composepkg.SetImageTag(composeYAML, tag)
		}
		if err != nil {
			return "", "", err
		}
	}
	if !found {
		return "", "", fmt.Errorf("no service %q with an image", service)
	}
	return composeYAML, env, nil
}

// upsertEnv sets KEY=value in a .env text, replacing the line that has the
// key or adding one at the end; everything else stays as written.
func upsertEnv(env, key, value string) string {
	lines := strings.Split(env, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), key+"=") {
			lines[i] = key + "=" + value
			return strings.Join(lines, "\n")
		}
	}
	if env != "" && !strings.HasSuffix(env, "\n") {
		env += "\n"
	}
	return env + key + "=" + value + "\n"
}

// pinService freezes one service's image to the digest its tag resolves to
// now ("repo:tag" -> "repo:tag@sha256:..."); env fills in a tag written as a
// variable before the registry is asked.
func pinService(composeYAML, service string, env map[string]string) (string, error) {
	images, err := composepkg.ServiceImageList(composeYAML)
	if err != nil {
		return "", err
	}
	for _, im := range images {
		if im.Service != service {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		digest, err := registry.Digest(ctx, composepkg.ExpandEnv(im.Image, env))
		if err != nil {
			return "", err
		}
		return composepkg.SetServiceImage(composeYAML, service, im.Image+"@"+digest)
	}
	return "", fmt.Errorf("no service %q with an image", service)
}

// stackGroup assigns the stack to a sidebar group (empty = ungrouped).
func (s *server) stackGroup(w http.ResponseWriter, r *http.Request, name string) {
	var body struct {
		Group string `json:"group"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid body", 400)
		return
	}
	if err := s.manager.SetGroup(name, strings.TrimSpace(body.Group)); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

// handleReorder persists the sidebar's drag-and-drop layout: the client sends
// every stack in its new top-to-bottom order with its (possibly changed) group,
// and the manager stamps order + group in one pass.
func (s *server) handleReorder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Items []stack.OrderItem `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid body", 400)
		return
	}
	if err := s.manager.Reorder(body.Items); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

// lifecycleLocks serializes the operations that change a stack's running
// state, one lock per stack. Two compose runs in the same directory race on
// container state and podman's storage lock, and the loser fails with a
// cryptic error after the winner has already half-changed things -- which is
// exactly what a double-click on Start, or Delete while an update is still
// pulling, produces. AppJail stacks queue behind directorLock inside the
// engine, but the overlap arrives here, at the HTTP layer, for both engines.
//
// Held with TryLock, not Lock: the caller is a browser waiting on a streamed
// response, so the second click is refused immediately rather than parked
// behind a ten-minute pull.
var lifecycleLocks sync.Map

// busyOps names what each locked stack is doing. While an install or up
// pulls, podman shows no container, so the page read the stack as stopped --
// a "problem" -- and offered Start, which ran a second up alongside the first.
var busyOps sync.Map

// busyOp is what a locked stack is doing, and since when.
type busyOp struct {
	action string
	since  time.Time

	mu   sync.Mutex
	stop func() // set once only a health watch is left: ends it early
}

// watching says the op is down to its health watch, which the next action
// may end and take over from.
func (op *busyOp) watching() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.stop != nil
}

func loadBusy(name string) *busyOp {
	if v, ok := busyOps.Load(name); ok {
		return v.(*busyOp)
	}
	return nil
}

// watchable lets the operation holding name's lock be taken over once it is
// down to its health watch: the stack reads as idle from then on, and the next
// action ends the watch instead of being refused (see lockStackAs). Only for
// operations whose watch is their last step -- an up that recreated and then
// started the rest would start them after the action that took over, which is
// why Apply now starts the rest before its check.
func watchable(ctx context.Context, name string) context.Context {
	op := loadBusy(name)
	if op == nil {
		return ctx
	}
	return engine.WithWatchHook(ctx, func(stop func()) {
		op.mu.Lock()
		op.stop = stop
		op.mu.Unlock()
		publishBusy(name, "")
	})
}

// handover is how long an action waits for a watched operation to wind down
// once its watch is ended: the end of the watch, keeping addresses, and
// recording the outcome.
var handover = 15 * time.Second

// busyEvents carries busy changes to open pages, next to the status loop's.
var (
	busyEvents     *eventHub
	busyStatusPush func(name string)
)

func publishBusy(name, action string) {
	if busyEvents == nil {
		return
	}
	if action == "" && busyStatusPush != nil {
		busyStatusPush(name)
	}
	if b, err := json.Marshal(map[string]string{"type": "stack-busy", "name": name, "busy": action}); err == nil {
		busyEvents.publish(b)
	}
}

// lockStackAs is lockStack that also says what the stack is busy with.
func lockStackAs(name, action string) (unlock func(), ok bool) {
	u, ok := lockStack(name)
	if !ok {
		u, ok = takeOver(name)
	}
	if !ok {
		return nil, false
	}
	busyOps.Store(name, &busyOp{action: action, since: time.Now()})
	outputs.start(name, action) // kept from the first moment, before the stream exists
	publishBusy(name, action)
	return func() {
		outputs.finish(name)
		busyOps.Delete(name)
		// Before the unlock: after it, a taker's own busy could go out first
		// and this would clear it.
		publishBusy(name, "")
		u()
	}, true
}

// lockStackTakingOver takes name's lock as lockStackAs does -- ending a
// stay-up watch rather than refusing -- for a change too quick to show as
// busy or to start an Output of its own (the restart policy).
func lockStackTakingOver(name string) (unlock func(), ok bool) {
	if u, ok := lockStack(name); ok {
		return u, true
	}
	return takeOver(name)
}

// takeOver ends the health watch of the operation holding name's lock and
// waits for it to wind down. Refused, as before, when the holder is not down
// to its watch, or when another action took over first: a second click must
// not queue behind the first one's pull.
func takeOver(name string) (unlock func(), ok bool) {
	op := loadBusy(name)
	if op == nil {
		return nil, false
	}
	op.mu.Lock()
	stop := op.stop
	op.mu.Unlock()
	if stop == nil {
		return nil, false
	}
	stop()
	for deadline := time.Now().Add(handover); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if u, ok := lockStack(name); ok {
			return u, true
		}
		if cur := loadBusy(name); cur != nil && cur != op {
			return nil, false
		}
	}
	return nil, false
}

// busyWith is what a stack is busy with, or "". An operation down to its
// health watch is not: the next action takes over from it.
func busyWith(name string) string {
	if op := loadBusy(name); op != nil && !op.watching() {
		return op.action
	}
	return ""
}

func lockStack(name string) (unlock func(), ok bool) {
	if stopping.Load() {
		return nil, false // fjordd is stopping: start nothing it would abandon
	}
	mu, _ := lifecycleLocks.LoadOrStore(name, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	if !m.TryLock() {
		return nil, false
	}
	return m.Unlock, true
}

// requestedServices reads the optional {"services": [...]} body of an update:
// which services to pull and recreate, none meaning all. Each must be one of
// the stack's own -- compose would otherwise answer a typo with "no such
// service" halfway through, after the pull. engineKnows covers a stack with
// no compose to name them (a native appjail one), or whose engine names its
// services differently.
func requestedServices(r *http.Request, st *stack.Stack, engineKnows func() []string) ([]string, error) {
	var req struct {
		Services []string `json:"services"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
			return nil, fmt.Errorf("invalid JSON payload: %v", err)
		}
	}
	if len(req.Services) == 0 {
		return nil, nil
	}
	if err := knownServices(st, req.Services, engineKnows); err != nil {
		return nil, err
	}
	return req.Services, nil
}

// engineServices names a stack's services as its engine runs them, asked
// only when needed: the registry of a running image is a call per service.
func (s *server) engineServices(ctx context.Context, st *stack.Stack) func() []string {
	return func() []string {
		var names []string
		ris, _ := s.backendFor(st).RunningImages(ctx, st)
		for _, ri := range ris {
			names = append(names, ri.Service)
		}
		return names
	}
}

// stackLifecycle runs up/down/update/restart, streaming the backend's output.
func (s *server) stackLifecycle(w http.ResponseWriter, r *http.Request, name, action string) {
	s.lifecycle(w, r, name, action, nil)
}

// lifecycle is stackLifecycle with a step that runs once the stack's lock is
// held, before the stack is read: rollback writes its pin there. Written
// first, a busy stack refused the update and kept the pin -- the compose
// said the old image while the container still ran the new one.
func (s *server) lifecycle(w http.ResponseWriter, r *http.Request, name, action string, locked func() error) {
	if _, err := s.manager.Get(name); err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}

	unlock, ok := lockStackAs(name, action)
	if !ok {
		http.Error(w, anotherOperation(name), http.StatusConflict)
		return
	}
	defer unlock()
	if locked != nil {
		if err := locked(); err != nil {
			replyErr(w, err)
			return
		}
	}
	// Read under the lock: locked may have changed it, and so may a save
	// made while this waited to take over a stay-up watch. The mark first:
	// a save after it is not in what this applies.
	read := s.pending.now()
	st, err := s.manager.Get(name)
	if err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}

	// Generous timeout: update pulls images, which can be slow.
	ctx, cancel := context.WithTimeout(context.Background(), actionTimeout())
	defer cancel()

	// One line per operator action: without it an incident has to be
	// reconstructed from state.json mtimes and podman events.
	log.Printf("%s %s (%s)", action, name, st.EngineName())

	// Catch doomed bring-ups (taken ports) with a clear message before the
	// compose engine turns them into cryptic failures.
	if action == "up" || action == "update" {
		if problems := s.preflight(ctx, st); len(problems) > 0 {
			http.Error(w, "pre-flight failed:\n  "+strings.Join(problems, "\n  "), 409)
			return
		}
	}

	var stream io.ReadCloser
	var chose string // what chooseAddresses did, said first
	note := noteForAction(r, action)
	switch action {
	case "up":
		s.prepareStackGPU(st)
		chose = s.chooseAddresses(ctx, st)
		// Changes a Save left pending are recreated first, by name and
		// verified -- not left to podman-compose, which keeps the old container
		// and exits 0 when the teardown is refused. Then the rest comes up.
		be := s.backendFor(st)
		pending := s.pendingFor(st)
		if st.State != nil && st.State.PersistentJail && len(pending) > 0 {
			closeShellsForStack(name)
			if pj, ok := be.(engine.PersistentJailer); ok {
				note.action, note.services = history.Apply, pending
				oldDS, companionDS, oldIsRoot := s.resolveStackDatasets(ctx, st)
				hadRootSnaps := false
				if oldIsRoot && oldDS != "" {
					if snaps, serr := dataset.ListSnapshots(ctx, oldDS, false); serr == nil && len(snaps) > 0 {
						hadRootSnaps = true
					}
				}
				pr, pw := io.Pipe()
				go func() {
					defer pw.Close()
					if err := pj.ApplyJailConfig(ctx, st, pw); err != nil {
						fmt.Fprintf(pw, "[error] %v\n", err)
						return
					}
					if hadRootSnaps {
						engine.InvalidateJailStorage(name)
						newDS, _, newIsRoot := s.resolveStackDatasets(ctx, st)
						if newIsRoot && newDS != "" && newDS != oldDS {
							const applySnapNote = "After applying container changes"
							if snap, serr := dataset.SnapshotManualUnowned(ctx, newDS, applySnapNote, time.Now().UTC()); serr == nil {
								mirrorCompanionSnapshot(ctx, companionDS, snap, applySnapNote, "")
								fmt.Fprintf(pw, "[fjord] saved a fresh restore point on the new container layer: %s\n", snap)
							}
						}
					}
				}()
				stream = s.clearPendingAfter(name, pending, read, pr)
			} else {
				stream, err = be.Up(ctx, st)
			}
		} else if rec, ok := be.(engine.Recreator); ok && len(pending) > 0 {
			closeShellsForStack(name)
			note.action, note.services = history.Apply, pending
			// Its stay-up check is its last step, so it can be taken over.
			var first io.ReadCloser
			if first, err = rec.Recreate(watchable(ctx, name), st, pending); err == nil {
				stream = s.clearPendingAfter(name, pending, read, first)
			}
		} else {
			stream, err = be.Up(ctx, st)
		}
	case "down":
		closeShellsForStack(name)
		stream, err = s.backendFor(st).Down(ctx, st)
	case "update":
		if st.State == nil || !st.State.PersistentJail {
			closeShellsForStack(name)
		}
		var services []string
		if services, err = requestedServices(r, st, s.engineServices(ctx, st)); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		note.services = services
		stream, err = s.updateStream(ctx, st, read, services, r.Context().Value(isRollbackKey{}) == nil)
	case "restart":
		closeShellsForStack(name)
		s.prepareStackGPU(st)
		stream, err = s.backendFor(st).Restart(ctx, st)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.writeHistory(name, note, true, err.Error())
		http.Error(w, err.Error(), 500)
		return
	}
	if chose != "" {
		stream = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(strings.NewReader(chose), stream), stream}
	}
	if action != "down" {
		stream = s.keepAfter(ctx, st, stream)
	}
	stream = s.recordOutcome(name, action, note, stream)

	// Record operator intent so start-on-boot can restore it after a
	// fjordd/host restart. Best-effort: a state write failure must not abort
	// the lifecycle op the user asked for. An update leaves the intent as it
	// was: a stopped stack is updated without being started.
	if desired := map[string]string{"up": "running", "down": "stopped", "restart": "running"}[action]; desired != "" {
		if err := s.manager.SetDesiredState(name, desired); err != nil {
			log.Printf("%s %s: persist desired_state: %v", action, name, err)
		}
	}
	s.health.reset(name)

	streamOutput(w, stream)
	s.invalidateDiskUsage(s.backendFor(st))

	// The fleet cache holds its verdict for half an hour, and it is what the
	// badge reads. Without this, updating a stack that really was behind left
	// "update available" on screen afterwards -- so the obvious move was to
	// update again, and again, each one working and none of them changing
	// what the page said. Only the two actions that pull: a registry check
	// per stack is rate-limited, and down/restart cannot move an image.
	if action == "up" || action == "update" {
		s.fleet.forget(name)
	}
}

// dropPrivateNetwork removes the segment fjord made for a stack once the stack
// is gone. Nothing did, so every multi-network install left one behind
// (listed as an ordinary network with its stack long deleted). One something
// still uses is left alone.
func (s *server) dropPrivateNetwork(be engine.Backend, stackName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	nets, err := be.Networks(ctx)
	if err != nil {
		return
	}
	claimed := map[string]bool{}
	if s.manager != nil {
		if list, err := s.manager.List(); err == nil {
			for _, other := range list {
				if other.Name == stackName {
					continue
				}
				claimed[privateNetworkName(other.Name)] = true
				claimed[s.stackPrivateNetwork(other.Name)] = true
			}
		}
	}
	for _, net := range privateNetworkNames(stackName) {
		if claimed[net] || !slices.ContainsFunc(nets, func(n engine.Network) bool { return n.Name == net }) {
			continue
		}
		switch err := be.RemoveNetwork(ctx, net, false); {
		case err == nil:
			log.Printf("delete %s: removed its private network %s", stackName, net)
		case errors.Is(err, engine.ErrInUse):
			log.Printf("delete %s: kept its private network %s, still in use", stackName, net)
		default:
			log.Printf("delete %s: could not remove its private network %s: %v", stackName, net, err)
		}
	}
}

// busyWords is an action as the 409 says it.
var busyWords = map[string]string{
	"up": "starting", "down": "stopping", "restart": "restarting", "update": "updating",
	"install": "installing", "installing": "installing", "deleting": "being deleted",
}

// anotherOperation says what a stack is already doing and for how long, for
// the 409. A bare "another operation is running" left a Delete refused with
// no way to tell a pull still going from one stuck (immich, 2026-10-04).
func anotherOperation(name string) string {
	op := loadBusy(name)
	if op == nil {
		return "another operation is already running on this stack; wait for it to finish"
	}
	what := busyWords[op.action]
	if what == "" {
		what = "busy (" + op.action + ")"
	}
	return fmt.Sprintf("%s is %s (for %s); wait for it to finish, or watch it in Output",
		name, what, time.Since(op.since).Round(time.Second))
}

// noBuildForRetag is the refusal when the image a retag would put a service
// on (every service when none is named) has no build for this host.
func (s *server) noBuildForRetag(ctx context.Context, compose, service, tag string) string {
	return s.noBuildForRetagOn(ctx, compose, service, tag, "")
}

func (s *server) noBuildForRetagOn(ctx context.Context, compose, service, tag, eng string) string {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, svc := range composepkg.ParseServices(compose, nil) {
		if service != "" && svc.Name != service {
			continue
		}
		if why := s.noBuildHereOn(ctx, registry.Repo(svc.Image), tag, eng); why != "" {
			return why
		}
	}
	return ""
}

// directorSetTag moves one director service to tag, pinned to the digest
// the tag resolves to now when asked, written into the director alone.
func (s *server) directorSetTag(ctx context.Context, st *stack.Stack, service, tag string, pin bool) error {
	cur := directorImage(st, service)
	if cur == "" {
		return httpError{400, "no service " + service + " in the director"}
	}
	if why := s.noBuildHereOn(ctx, registry.Repo(cur), tag, st.EngineName()); why != "" {
		return httpError{http.StatusConflict, why}
	}
	img := imageRepo(cur) + ":" + tag
	if pin {
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		digest, err := registry.Digest(dctx, img)
		if err != nil {
			return httpError{502, err.Error()}
		}
		img += "@" + digest
	}
	_, err := s.manager.Update(st.Name, func(fresh *stack.Stack) error {
		if err := unchangedSince(fresh, st); err != nil {
			return err
		}
		if err := setServiceImage(fresh, service, img); err != nil {
			return httpError{400, err.Error()}
		}
		return nil
	})
	return err
}

// unchangedSince refuses a change worked out from snap when the stack has
// been saved since. Set tag asks the registry first (up to 30s, outside the
// lock); writing its answer over a save made meanwhile would undo that save.
func unchangedSince(fresh, snap *stack.Stack) error {
	if fresh.Compose != snap.Compose || fresh.Env != snap.Env || fresh.Director != snap.Director {
		return httpError{http.StatusConflict, fresh.Name + " was changed while fjord looked up that version; try again"}
	}
	return nil
}

// stackDismissFailure forgets the stack's last failure. Without it Dismiss
// lasted only as long as the page: a failure no later action clears (a slow
// inspect read as "gone") came back on every reload.
func (s *server) stackDismissFailure(w http.ResponseWriter, name string) {
	if _, err := s.manager.Get(name); err != nil {
		http.Error(w, "Stack not found", 404)
		return
	}
	err := s.manager.UpdateState(name, func(st *stack.State) *stack.State {
		if st == nil || st.LastFailure == nil {
			return nil
		}
		st.LastFailure = nil
		return st
	})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
