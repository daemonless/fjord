package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
)

// preflight checks a stack can plausibly come up BEFORE handing it to the
// compose engine, whose own failures are notoriously cryptic ("no such file or
// directory" for a taken port). Returns human-readable problems; empty = go.
//
// Two layers of port checking:
//  1. ports published by other CONTAINERS (via the engine, names the culprit);
//  2. ports held by host PROCESSES, via a TCP dial probe against
//     FJORD_HOST_ADDR (default 127.0.0.1 -- right for host-network deploys;
//     set it to the host's LAN IP when fjordd runs on its own macvlan IP).
//
// The stack's own already-held ports are skipped so re-upping a running stack
// never self-conflicts.
func (s *server) preflight(ctx context.Context, st *stack.Stack) []string {
	return s.preflightCreated(ctx, st, nil)
}

func (s *server) preflightCreated(ctx context.Context, st *stack.Stack, createdDirs map[string]bool) []string {
	if st.Director == "" && (st.State == nil || !st.State.PersistentJail || strings.TrimSpace(st.Compose) != "") {
		if err := composepkg.ValidateYAML(st.Compose); err != nil {
			return []string{err.Error()}
		}
	}
	env := st.EnvMap()

	problems := s.provisionBindDirsCreated(st, env, createdDirs)

	// A stack attached to a static network with no address cannot start: that
	// network allocates nothing. Caught here so bringing one up says why,
	// instead of podman-compose reporting "IP address not provided by IPAM"
	// against a container id. Install and save refuse it too -- this is for
	// the stack that already exists, or whose network changed under it.
	atts := composepkg.AttachedNetworks(st.Compose)
	if len(atts) == 0 {
		for _, list := range composepkg.ServiceAttachments(st.Compose) {
			atts = append(atts, list...)
		}
	}
	if st.Director != "" {
		atts = directorAttachmentsWithCompose(st.Director, st.Compose)
	}
	if msg := attachmentsUnusable(atts, s.engineNetworks(ctx, st.EngineName())); msg != "" {
		problems = append(problems, msg)
	}
	return append(problems, s.conflicts(ctx, st, fixOnStackPage)...)
}

// conflicts is what another stack, container or host process already holds
// that this stack would take: a pinned address, or a published port. It
// writes nothing, so install asks it before the stack is saved.
func (s *server) conflicts(ctx context.Context, st *stack.Stack, where string) []string {
	env := st.EnvMap()
	// An address pinned here that another stack has: starting would put two
	// containers on one address, and whichever the router believes wins.
	problems := clashes(st, s.takenAddresses(ctx, st.Name), where)

	ports := hostPublishedPorts(st.Compose, env)
	hostPorts := s.hostNetworkPorts(ctx, st, env)
	if len(ports) == 0 && len(hostPorts) == 0 {
		return problems
	}

	// Ports this stack's own containers currently hold. A running host-network
	// container holds everything its image exposes, so re-upping never trips
	// on its own postgres.
	own := map[string]bool{}
	running := map[string]bool{}
	runningSvc := map[string]bool{}
	if status, err := s.backendFor(st).Status(ctx, st); err == nil {
		for _, c := range status.Containers {
			running[c.Name] = c.State == "running"
			if c.Service != "" {
				runningSvc[c.Service] = c.State == "running"
			}
			for _, p := range c.Ports {
				proto := p.Protocol
				if proto == "" {
					proto = "tcp"
				}
				own[fmt.Sprintf("%d/%s", p.HostPort, proto)] = true
			}
		}
	}
	for _, hp := range hostPorts {
		if ownsHostPort(hp, running, runningSvc) {
			own[hp.key] = true
		}
	}

	used, _ := s.primaryBackend().UsedPorts(ctx) // best-effort; nil on error
	// The default engine only knows its own containers.
	taken := s.otherStackPorts(st)
	project := strings.ToLower(st.Name) + "_"
	hostAddr := os.Getenv("FJORD_HOST_ADDR")
	if hostAddr == "" {
		hostAddr = "127.0.0.1"
	}

	for _, p := range ports {
		key := fmt.Sprintf("%d/%s", p.Host, p.Proto)
		if own[key] {
			continue
		}
		if holder, ok := used[key]; ok && !strings.HasPrefix(holder, project) {
			problems = append(problems,
				fmt.Sprintf("port %s is already published by container %q -- stop it or change this stack's port", key, holder))
			continue
		}
		if other, ok := taken[key]; ok {
			problems = append(problems,
				fmt.Sprintf("port %s is already used by the stack %q -- stop it or change this stack's port", key, other))
			continue
		}
		if p.Proto == "tcp" && tcpInUse(hostAddr, p.Host) {
			problems = append(problems,
				fmt.Sprintf("port %s is already in use by a process on the host -- free it or change this stack's port", key))
		}
	}
	seen := map[string]bool{}
	for _, hp := range hostPorts {
		if own[hp.key] || seen[hp.key] {
			continue
		}
		seen[hp.key] = true
		if holder, ok := used[hp.key]; ok && !strings.HasPrefix(holder, project) {
			problems = append(problems,
				fmt.Sprintf("port %s (%s, network_mode: host) is already published by container %q", hp.key, hp.service, holder))
			continue
		}
		if other, ok := taken[hp.key]; ok {
			problems = append(problems,
				fmt.Sprintf("port %s (%s, network_mode: host) is already used by the stack %q", hp.key, hp.service, other))
			continue
		}
		if hp.proto == "tcp" && tcpInUse(hostAddr, hp.port) {
			problems = append(problems,
				fmt.Sprintf("port %s is already in use on the host, and %q runs on the host network so it can't bind it -- another stack with the same sidecar? stop it or move this stack off network_mode: host", hp.key, hp.service))
		}
	}
	return problems
}

// ownsHostPort: the host-network service behind hp is running as part of
// this stack, so what it holds is the stack's own. By the engine's name
// for it, or by service: a `container_name:` (pkg-cache) is not
// <stack>_<service>_1, and the mismatch refused to recreate a running
// stack over its own port 80 (jupiter, 2026-10-24 and 25).
func ownsHostPort(hp hostPort, running, runningSvc map[string]bool) bool {
	return running[hp.container] || runningSvc[hp.service]
}

// tcpInUse reports whether something answers on addr:port right now.
func tcpInUse(addr string, port int) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(addr, strconv.Itoa(port)), 300*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// hostPort is one port a network_mode: host service will bind on the host,
// taken from its image's EXPOSE since host-network services never list it
// in `ports:` (a postgres sidecar on 5432, say).
type hostPort struct {
	key       string // "5432/tcp"
	port      int
	proto     string
	service   string
	container string // the container name the engine reports for the service
}

// hostNetworkPorts lists the ports every network_mode: host service will
// take, for images already present. Two stacks that both ship a host-network
// postgres collide on 5432 and the second one crash-loops with nothing but a
// generic "Address already in use" in the sidecar's log -- pre-flight is the
// only place that can say so plainly. Best-effort: an image not pulled yet
// contributes nothing from EXPOSE. The stack's own web port
// (x-fjord.web_port) is known whatever the image state, so a host-network
// app whose page port another stack publishes is refused at install, not
// found crash-looping (plausible over zensical's 8000, netlab 2026-10-25).
func (s *server) hostNetworkPorts(ctx context.Context, st *stack.Stack, env map[string]string) []hostPort {
	be, exposes := s.backendFor(st).(engine.ImageExposer)
	var out []hostPort
	hint := hostWebPort(st)
	for _, svc := range composepkg.ParseServices(st.Compose, env) {
		if !svc.NetworkHost || svc.Image == "" {
			continue
		}
		container := strings.ToLower(st.Name) + "_" + svc.Name + "_1"
		if hint > 0 {
			out = append(out, hostPort{key: fmt.Sprintf("%d/tcp", hint), port: hint, proto: "tcp", service: svc.Name, container: container})
			hint = 0 // one page, held by the first host-network service
		}
		if !exposes {
			continue
		}
		keys, err := be.ImageExposedPorts(ctx, svc.Image)
		if err != nil {
			continue
		}
		for _, k := range keys {
			portStr, proto, _ := strings.Cut(k, "/")
			port, err := strconv.Atoi(portStr)
			if err != nil {
				continue
			}
			if proto == "" {
				proto = "tcp"
			}
			out = append(out, hostPort{
				key: fmt.Sprintf("%d/%s", port, proto), port: port, proto: proto,
				service: svc.Name, container: container,
			})
		}
	}
	return out
}

// provisionBindDirs auto-creates missing bind-mount source dirs, chowned to
// the stack's PUID/PGID (default 1000:1000) -- so a fresh or hand-edited
// stack never dies on "config dir doesn't exist", and never on a dir the
// runtime created root-owned on its behalf (podman does that, and the app
// then can't write its own cache). On the host any path qualifies; a jailed
// fjordd only sees the fjord root, and creating through a broader host bind
// would risk writing under hidden mountpoints (nullfs doesn't cross nested
// mounts), so in container mode only paths under the managed root are
// touched. Existing dirs are never chowned. Creation FAILURES are returned as
// problems; paths we can't see are left for the runtime to report.
func (s *server) provisionBindDirs(st *stack.Stack, env map[string]string) []string {
	return s.provisionBindDirsCreated(st, env, nil)
}

func (s *server) provisionBindDirsCreated(st *stack.Stack, env map[string]string, createdDirs map[string]bool) []string {
	root := s.fjordRoot + string(os.PathSeparator)
	anywhere := doctor.Mode() == "host"
	uid, gid := 1000, 1000
	if n, err := strconv.Atoi(env["PUID"]); err == nil {
		uid = n
	}
	if n, err := strconv.Atoi(env["PGID"]); err == nil {
		gid = n
	}
	var problems []string
	enforcing := selinuxEnforcingFn()
	for _, b := range composepkg.BindMounts(st.Compose, env) {
		clean := filepath.Clean(b.Source)
		cleanRoot := filepath.Clean(root)
		canCreate := anywhere || clean == cleanRoot || strings.HasPrefix(clean, cleanRoot+string(filepath.Separator))
		if !canCreate && !enforcing {
			continue // jailed fjordd: outside the managed root is not ours to create
		}
		// A file mounted on its own (one config file) is there already:
		// only missing folders are made.
		created := false
		if canCreate {
			if fi, err := os.Stat(clean); err != nil || fi.IsDir() {
				// Never through a link a container could have planted (review
				// 1.3): a dangling one in its data folder made fjord create and
				// chown the folder it named, wherever that was.
				created, err = manifest.MkdirOwned(clean, 0o755, uid, gid)
				if err != nil {
					problems = append(problems, fmt.Sprintf("bind mount %s: cannot create: %v", clean, err))
					continue
				}
			}
		}
		if created {
			log.Printf("preflight %s: provisioned %s (uid %d)", st.Name, clean, uid)
		}
		if !enforcing {
			continue
		}
		// fjord's own folders get the label podman's :z gives; anyone else's
		// is left as it is and named, with the fix.
		ours := created || createdDirs[clean] || s.isAppData(clean) || s.isFolderSet(clean)
		label, problem := selinuxAction(clean, selinuxTypeFn(clean), b.Options, ours)
		if problem != "" {
			problems = append(problems, problem)
		} else if label {
			if err := labelForContainersFn(clean); err != nil {
				problems = append(problems, fmt.Sprintf("bind mount %s: could not label it for containers (SELinux): %v", clean, err))
			} else {
				log.Printf("preflight %s: labelled %s for containers (SELinux)", st.Name, clean)
			}
		}
	}
	return problems
}

// isAppData reports whether path is under one of the App data folders.
func (s *server) isAppData(path string) bool {
	for _, l := range s.appDataLocations() {
		if l = filepath.Clean(l); path == l || strings.HasPrefix(path, l+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// isFolderSet reports whether path is under one of the configured Folder sets.
func (s *server) isFolderSet(path string) bool {
	if s.fjordRoot == "" {
		return false
	}
	for _, fs := range loadSettings(s.fjordRoot).FolderSets {
		for _, f := range fs.Folders {
			f = strings.TrimSpace(f)
			if !filepath.IsAbs(f) || strings.Contains(f, "{{") {
				continue
			}
			l := filepath.Clean(f)
			if l == "/" {
				continue
			}
			if path == l || strings.HasPrefix(path, l+string(os.PathSeparator)) {
				return true
			}
		}
	}
	return false
}

// otherStackPorts are the host ports the other stacks set to run publish
// ("3456/tcp" -> stack), from their config: a jail's port is a pf redirect
// nothing can probe, and a live status may not have arrived yet.
func (s *server) otherStackPorts(st *stack.Stack) map[string]string {
	out := map[string]string{}
	stacks, err := s.manager.List()
	if err != nil {
		return out
	}
	for _, o := range stacks {
		if o.Name == st.Name || o.State == nil || o.State.DesiredState != "running" {
			continue
		}
		o, err := s.manager.Get(o.Name) // List carries no compose or env
		if err != nil {
			continue
		}
		for _, p := range hostPublishedPorts(o.Compose, o.EnvMap()) {
			out[portKey(p)] = o.Name
		}
	}
	return out
}

// hostPublishedPorts are the ports a stack's services bind on the host. A
// service whose every network gives it an address of its own binds nothing
// here: its ports live on that address, and two such stacks sharing a port
// is the point of giving them one. Decided per service, not per stack (review
// 2.4): a stack with a private segment still publishes its front service.
func hostPublishedPorts(composeYAML string, env map[string]string) []composepkg.PublishedPort {
	atts := composepkg.ServiceAttachments(composeYAML)
	var out []composepkg.PublishedPort
	for _, svc := range composepkg.ParseServices(composeYAML, env) {
		if onlyOwnAddresses(atts[svc.Name]) {
			continue
		}
		for _, p := range svc.Ports {
			out = append(out, composepkg.PublishedPort{Host: p.Host, Proto: cmp.Or(p.Proto, "tcp")})
		}
	}
	return out
}

func onlyOwnAddresses(atts []composepkg.Attachment) bool {
	for _, a := range atts {
		if !ownAddress(a.Network) {
			return false
		}
	}
	return len(atts) > 0
}

func portKey(p composepkg.PublishedPort) string {
	return fmt.Sprintf("%d/%s", p.Host, cmp.Or(p.Proto, "tcp"))
}
