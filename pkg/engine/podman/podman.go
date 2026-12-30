package podman

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/stack"
)

// Backend implements the engine.Backend interface for Podman.
type Backend struct {
	http    httpDoer // libpod REST API over the podman unix socket, see socket.go
	sock    string   // socket path, for raw-dialing the exec hijack
	net     netBackend
	dfCache diskUsageCache
}

// NewBackend initializes the Podman execution engine.
func NewBackend() engine.Backend {
	b := &Backend{http: newSocketClient(), sock: socketPath()}
	// Asked now so the first page already reads networks the right way.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		b.networkBackend(ctx)
	}()
	return b
}

// Descriptor registers podman as an engine. It's the default runtime and is
// treated as always available where fjord runs (the podman socket's health is
// reported separately by the doctor).
var Descriptor = engine.Descriptor{
	Name:            "podman",
	Description:     "OCI containers via podman + podman-compose.",
	Package:         "podman",
	PersistentJails: true,
	Available: func() (bool, string, string) {
		if _, err := exec.LookPath("podman"); err != nil {
			return false, "podman not found in PATH", ""
		}
		return true, "", ""
	},
	New: func() engine.Backend { return NewBackend() },
}

// Up brings a stack up. Streamed as create-then-start.
func (b *Backend) Up(ctx context.Context, s *stack.Stack) (io.ReadCloser, error) {
	if isPersistentJail(s) {
		engine.InvalidateJailStorage(s.Name)
		return streamPodmanCmd(ctx, "start", s.Name), nil
	}
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		b.bringUp(ctx, pw, s, recreateChanged, nil)
	}()
	return pr, nil
}

// installWindow is how long the services of a fresh install are watched. It
// is longer than an update's: on first boot an app may restart under s6
// while its database initialises, and is judged only at the end, with no
// grace, so it has to have had the time.
var installWindow = 60 * time.Second

// UpWatched is Up for a fresh install: bring the stack up, then watch every
// service as an update does. A crash loop at install used to raise nothing --
// the bring-up had succeeded -- and the stack sat there failing with no
// banner. Not watched when the bring-up itself already failed.
func (b *Backend) UpWatched(ctx context.Context, s *stack.Stack) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		seen := &lastBytes{}
		up, upw := io.Pipe()
		go func() {
			defer upw.Close()
			b.bringUp(ctx, upw, s, recreateChanged, nil)
		}()
		io.Copy(io.MultiWriter(pw, seen), up)
		if strings.Contains(seen.String(), "[error]") {
			return
		}
		b.watchHealthy(ctx, pw, s, nil, installWindow, "install")
	}()
	return pr, nil
}

// bringUp brings a stack up WITHOUT a pod (`podman-compose --in-pod=false`).
// podman-compose's default pod-per-project needs an infra container, whose
// init is catatonit; on a host without it the pod is created with no infra
// and the member container dies with a bogus "no such file or directory".
// Without a pod each container is standalone, starts cleanly, and catatonit
// is not needed at all. After that we still `podman start` the stack's
// containers as a safety net (a no-op when compose already started them).
// Single-service stacks -- fjord's whole catalog -- don't need a pod's shared
// netns anyway.
// only limits it to those services (empty = the whole stack): only they are
// recreated, force-removed on a refused recreate, and started.
func (b *Backend) bringUp(ctx context.Context, pw *io.PipeWriter, s *stack.Stack, mode recreate, only []string) {
	if err := composepkg.ValidateYAML(s.Compose); err != nil {
		fmt.Fprintf(pw, "\n[error] %v\n", err)
		return
	}
	if why := b.heldOnOldNetwork(ctx, s); why != "" {
		fmt.Fprintf(pw, "\n[error] %s\n", why)
		return
	}
	b.removeOrphanStorage(ctx, pw, s.Name)
	b.dropOtherBackendContainers(ctx, pw, s)
	b.releaseOrphanAddresses(ctx, pw, s)
	// What compose up would pull, pulled first, so the images can be checked
	// before anything is torn down or created: podman pulls a wrong-arch
	// image with one WARNING and makes a container that cannot run. On a
	// recreate the old container would already be gone by then.
	if err := b.pullMissing(ctx, pw, s, only); err != nil {
		// Said why. Nothing was torn down yet, so a recreate keeps what runs.
		if mode == recreateAll {
			fmt.Fprintf(pw, "[fjord] nothing was replaced: the stack keeps what it runs\n")
		}
		return
	}
	if wrong := b.wrongPlatform(ctx, s, only); len(wrong) > 0 {
		fmt.Fprintf(pw, "\n%s\n[error] not started: pick a version built for %s\n", strings.Join(wrong, "\n"), hostPlatform())
		return
	}
	args := upArgs(mode, only)
	started := time.Now()
	// A copy of what compose says, to explain a failure its own words don't.
	seen := &lastBytes{}
	out := io.MultiWriter(pw, seen)
	err := b.composeUp(ctx, out, s, args...)
	if errors.Is(err, errDependencyFailed) {
		return // starting the rest anyway would only hide it
	}
	// A plain up tolerates a failure here: compose can leave a container in
	// "created" and the explicit `podman start` below recovers it. A recreate
	// cannot -- if the teardown was refused the OLD container is still there,
	// and starting it would report a successful update while running the image
	// the stack already had. That is the failure this whole path exists to stop.
	//
	// A refusal does not always fail the command: podman-compose prints
	// "active exec sessions ... name already in use", starts the old container
	// again and exits 0. So the retry is decided by the containers, not the
	// exit code -- any that predate this recreate were not replaced.
	if mode == recreateAll {
		stale := b.notRecreated(ctx, s, only, started)
		if err != nil || len(stale) > 0 {
			// The usual reason a teardown is refused is a lingering exec
			// session: podman keeps the record even after the process is gone,
			// `stop`, `rm` and `container cleanup` all refuse ("container state
			// improper"), and libpod has no endpoint to drop it. Only a
			// force-remove clears it. Safe to do here and nowhere else -- an
			// update is replacing these containers anyway.
			targets, why := only, fmt.Sprint(err)
			if err == nil {
				targets, why = stale, "left "+strings.Join(stale, ", ")+" in place"
			}
			fmt.Fprintf(pw, "\n[warn] recreate refused (%s); force-removing the containers being replaced and retrying\n", why)
			b.forceRemoveStackContainers(ctx, pw, s, targets)
			b.releaseOrphanAddresses(ctx, pw, s)
			if err = b.composeUp(ctx, out, s, args...); errors.Is(err, errDependencyFailed) {
				return
			}
		}
	}
	if b.explainNoDHCP(ctx, pw, seen.String(), s) {
		return // `podman start` would fail the same way
	}
	if err != nil && mode == recreateAll {
		fmt.Fprintf(pw, "\n[error] recreate failed, the stack still runs its previous image: %s\n", commandError(seen.String(), err))
		return
	}
	cs, err := b.listStackContainers(ctx, s.Name)
	if err != nil {
		// Don't dress a dead socket up as "compose made nothing" -- that sends
		// the operator to the compose file when the fix is `service podman
		// restart`.
		fmt.Fprintf(pw, "\n[error] cannot reach podman to list this stack's containers: %v\n", err)
		return
	}
	targets := ofServices(cs, only)
	names := containerNames(targets)
	if len(names) == 0 {
		if why := pullError(seen.String()); why != "" {
			fmt.Fprintf(pw, "\n[error] %s\n", why)
		} else if why := missingNetwork(seen.String()); why != "" {
			fmt.Fprintf(pw, "\n[error] %s\n", why)
		} else if why := composeRefusal(seen.String()); why != "" {
			fmt.Fprintf(pw, "\n[error] %s\n", why)
		} else {
			fmt.Fprintf(pw, "\n[error] compose created no containers to start\n")
		}
		return
	}
	if missing := missingServices(s, only, targets); len(missing) > 0 {
		if why := pullError(seen.String()); why != "" {
			fmt.Fprintf(pw, "\n[error] %s\n", why)
		} else {
			fmt.Fprintf(pw, "\n[error] compose did not create container(s) for: %s\n", strings.Join(missing, ", "))
		}
		return
	}
	seen.reset()
	err = b.runStreaming(ctx, out, s.Dir, "podman", append([]string{"start"}, names...)...)
	if err != nil && strings.Contains(seen.String(), "duplicate allocation is not allowed") {
		// A service that exited during `compose up` while waiting on its
		// database can still hold its host-local reservation when `start`
		// runs; release the stopped container's reservation and retry once.
		time.Sleep(500 * time.Millisecond)
		b.releaseOrphanAddresses(ctx, pw, s)
		seen.reset()
		err = b.runStreaming(ctx, out, s.Dir, "podman", append([]string{"start"}, names...)...)
	}
	if err != nil {
		if !b.explainNoDHCP(ctx, pw, seen.String(), s) {
			fmt.Fprintf(pw, "\n[error] start: %s\n", commandError(seen.String(), err))
			// podman's reason is often a symptom: an app that exits at once
			// (cloudflared with a wrong token) is restarted before its address
			// is freed, and start reports a duplicate CNI allocation. The
			// app's own last words are the cause.
			b.lastLogs(ctx, pw, s.Dir, names)
		}
	}
}

// lastLogs prints the last lines each container logged.
func (b *Backend) lastLogs(ctx context.Context, w io.Writer, dir string, names []string) {
	for _, n := range names {
		fmt.Fprintf(w, "\n%s's last log lines:\n", n)
		b.runStreaming(ctx, w, dir, "podman", "logs", "--tail", "15", n)
	}
}

func missingServices(s *stack.Stack, only []string, present []libpodContainer) []string {
	want := only
	if len(want) == 0 {
		for _, svc := range composepkg.ParseServices(s.Compose, s.EnvMap()) {
			want = append(want, svc.Name)
		}
	}
	have := map[string]bool{}
	for _, c := range present {
		if svc := composeService(c.Labels); svc != "" {
			have[svc] = true
		}
	}
	var missing []string
	for _, svc := range want {
		if !have[svc] {
			missing = append(missing, svc)
		}
	}
	return missing
}

// explainNoDHCP says in plain words why a container on a DHCP network did not
// start, when CNI's epair plugin or netavark's dhcp-proxy reports that nothing
// answered. Raw timeout text does not say the network never reaches this host,
// so people retry or blame the app.
func (b *Backend) explainNoDHCP(ctx context.Context, w io.Writer, output string, s *stack.Stack) bool {
	bridge := noDHCPBridge(output)
	if bridge == "" {
		if !noDHCPLease(output) {
			return false
		}
		bridge = b.stackDHCPBridge(ctx, s)
	}
	nets, _ := b.Networks(ctx)
	fmt.Fprintf(w, "\n[error] %s\n", noDHCPMessage(bridge, nets))
	return true
}

var noDHCPRe = regexp.MustCompile(`no DHCP response on (\S+)`)

// noDHCPBridge is the bridge the epair plugin got no DHCP answer on, or "".
func noDHCPBridge(output string) string {
	if m := noDHCPRe.FindStringSubmatch(output); m != nil {
		return m[1]
	}
	return ""
}

// noDHCPLease reports whether netavark failed waiting for a DHCP lease.
func noDHCPLease(output string) bool {
	if !strings.Contains(output, "unable to obtain lease") {
		return false
	}
	lower := strings.ToLower(output)
	return strings.Contains(lower, "timed out") || strings.Contains(lower, "timeout") || strings.Contains(lower, "nolease")
}

func (b *Backend) stackDHCPBridge(ctx context.Context, s *stack.Stack) string {
	if s == nil {
		return ""
	}
	var names []string
	for _, a := range composepkg.AttachedNetworks(s.Compose) {
		names = append(names, a.Network)
	}
	if cs, err := b.listStackContainers(ctx, s.Name); err == nil {
		for _, c := range cs {
			names = append(names, c.Networks...)
		}
	}
	for _, name := range names {
		if d, ok := hostnet.Get(name); ok && d.DHCP && d.Bridge != "" {
			return d.Bridge
		}
	}
	return ""
}

func noDHCPMessage(bridge string, nets []engine.Network) string {
	where := ""
	if bridge != "" {
		where = " on " + bridge
		for _, n := range nets {
			if n.Bridge == bridge {
				where = " on network " + n.Name + " (bridge " + bridge + ")"
				break
			}
		}
	}
	return "no DHCP server answered" + where + ", so the service got no address and did not start. " +
		"That network does not reach this host: its VLAN is not carried on this host's switch port, " +
		"or nothing serves DHCP on it. Put the service on another network in the Services tab."
}

// lastBytes keeps the last 16 KiB written to it: enough for an error at the
// end of a start, without holding a whole image pull.
type lastBytes struct{ b []byte }

func (l *lastBytes) Write(p []byte) (int, error) {
	l.b = append(l.b, p...)
	if over := len(l.b) - 16<<10; over > 0 {
		l.b = l.b[over:]
	}
	return len(p), nil
}

func (l *lastBytes) String() string { return string(l.b) }
func (l *lastBytes) reset()         { l.b = l.b[:0] }

// forceRemoveStackContainers force-removes this stack's own containers, used
// only to unwedge a refused recreate. Scoped to the stack's containers, so it
// can never touch anything else on the host.
func (b *Backend) forceRemoveStackContainers(ctx context.Context, pw *io.PipeWriter, s *stack.Stack, only []string) {
	cs, err := b.listStackContainers(ctx, s.Name)
	if err != nil {
		fmt.Fprintf(pw, "[warn] cannot reach podman to list this stack's containers: %v\n", err)
		return
	}
	names := containerNames(ofServices(cs, only))
	if len(names) == 0 {
		return
	}
	if err := b.runStreaming(ctx, pw, s.Dir, "podman", append([]string{"rm", "-f"}, names...)...); err != nil {
		fmt.Fprintf(pw, "[warn] force-remove: %v\n", err)
	}
}

// removeOrphanStorage drops "external" storage containers that carry this
// stack's own container names (<stack>_<service>_N). podman doesn't own
// those records -- they are what a storage wedge leaves behind when a stack
// is deleted -- and `compose up` refuses to reuse the name ("already in use
// by an external entity"), which bit a stack that got a deleted stack's id.
// A name in the stack's namespace can't be anything but its own leftover,
// so it is removed (with force: the stale record usually claims to be
// mounted) and the removal is reported in the output.
func (b *Backend) removeOrphanStorage(ctx context.Context, w io.Writer, project string) {
	out, err := exec.CommandContext(ctx, "podman", "ps", "-a", "--external", "--format", "json").Output()
	if err != nil {
		return
	}
	var list []struct {
		ID    string `json:"Id"`
		Names []string
		State string
	}
	if json.Unmarshal(out, &list) != nil {
		return
	}
	prefix := strings.ToLower(project) + "_"
	for _, c := range list {
		if !strings.EqualFold(c.State, "storage") {
			continue
		}
		for _, n := range c.Names {
			if strings.HasPrefix(strings.ToLower(n), prefix) {
				fmt.Fprintf(w, "[fjord] removing orphaned storage container %s (%s) left by an earlier stack\n", n, c.ID[:12])
				if o, err := exec.CommandContext(ctx, "podman", "rm", "--storage", "--force", c.ID).CombinedOutput(); err != nil {
					fmt.Fprintf(w, "[fjord] could not remove %s: %v: %s\n", n, err, strings.TrimSpace(string(o)))
				}
				break
			}
		}
	}
}

// Down tears a stack down. `compose down` can refuse to remove a container
// that has leaked exec sessions ("container state improper" -- interactive
// shells leave these behind on FreeBSD) -- and podman-compose sometimes exits
// 0 despite that. So trust the outcome, not the exit code: any containers
// still present afterwards are force-removed (rm -f ignores exec sessions),
// then the leftover compose network is dropped.
func (b *Backend) Down(ctx context.Context, s *stack.Stack) (io.ReadCloser, error) {
	if isPersistentJail(s) {
		engine.InvalidateJailStorage(s.Name)
		return streamPodmanCmd(ctx, "stop", s.Name), nil
	}
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		_ = b.runStreaming(ctx, pw, s.Dir, "podman", "compose", "down")
		// Force-remove survivors ONE AT A TIME, in passes: a single multi-arg
		// `rm -f a b c` trips podman's dependency check against stale state
		// ("has dependent containers ... already exists" for a container the
		// same command just removed). Individually, dependents fall in pass 1
		// and free their dependencies for pass 2.
		listFailed := false
		for pass := 0; pass < 3; pass++ {
			cs, err := b.listStackContainers(ctx, s.Name)
			if err != nil {
				fmt.Fprintf(pw, "\n[warn] cannot reach podman to check for surviving containers: %v\n", err)
				listFailed = true
				break
			}
			names := containerNames(cs)
			if len(names) == 0 {
				break
			}
			if pass == 0 {
				fmt.Fprintf(pw, "\n[fjord] containers survived compose down; force-removing\n")
			}
			for _, n := range names {
				_ = b.runStreaming(ctx, pw, s.Dir, "podman", "rm", "-f", n)
			}
		}
		// Only drop the compose network once the stack is CONFIRMED empty. A
		// failed list is not an empty list: removing the network out from
		// under containers that are still up is how a "down" turns into a
		// half-torn-down stack with no connectivity.
		if !listFailed {
			cs, err := b.listStackContainers(ctx, s.Name)
			switch {
			case err != nil:
				fmt.Fprintf(pw, "[warn] cannot confirm the stack is gone (%v); leaving %s_default in place\n",
					err, strings.ToLower(s.Name))
			case len(containerNames(cs)) == 0:
				_ = b.runStreaming(ctx, pw, s.Dir, "podman", "network", "rm", "-f", strings.ToLower(s.Name)+"_default")
			}
		}
		// A storage record podman's rm couldn't finish (wedged storage) would
		// outlive the stack under its name; sweep it now, not at the next Up.
		b.removeOrphanStorage(ctx, pw, s.Name)
	}()
	return pr, nil
}

// Restart does an explicit `compose stop` then `compose start`, NOT
// `compose restart`. The external podman-compose provider's "restart" recreates
// the container, so its new instance tries to bind published host ports before
// the old instance releases them -> "address already in use". Stopping first
// frees the port, then start rebinds it cleanly. Streamed as two steps.
func (b *Backend) Restart(ctx context.Context, s *stack.Stack) (io.ReadCloser, error) {
	if isPersistentJail(s) {
		engine.InvalidateJailStorage(s.Name)
		return streamPodmanCmd(ctx, "restart", s.Name), nil
	}
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		// stop, then the same create-then-start as Up: `podman compose start`
		// alone can leave a container in "created" on FreeBSD (seen with
		// sonarr), and bringUp's explicit `podman start` catches that.
		if why := b.heldOnOldNetwork(ctx, s); why != "" {
			fmt.Fprintf(pw, "\n[error] %s\n", why)
			return
		}
		seen := &lastBytes{}
		if err := b.runStreaming(ctx, io.MultiWriter(pw, seen), s.Dir, "podman", "compose", "stop"); err != nil {
			fmt.Fprintf(pw, "\n[error] stop: %s\n", commandError(seen.String(), err))
			return
		}
		b.bringUp(ctx, pw, s, recreateChanged, nil)
	}()
	return pr, nil
}

// Update pulls the latest images then FORCE-recreates the stack. If pull fails
// it stops before recreating so a bad pull can't tear down a working stack.
//
// The force matters: podman-compose only recreates when the compose file's hash
// changes, so pulling a moved tag left the old container running on the old
// image -- the pull succeeded, the UI said updated, and nothing had changed.
//
// services narrows both steps to those services. --no-deps keeps compose from
// recreating what they depend on, and it leaves what depends on THEM alone
// too: updating immich's database does not restart its server.
//
// Only the named services are pulled. What depends on them is recreated with
// them (see composepkg.WithDependents) but keeps the image it has -- updating
// the database must not quietly update the server too.
func (b *Backend) Update(ctx context.Context, s *stack.Stack, services []string) (io.ReadCloser, error) {
	if isPersistentJail(s) {
		return persistentPodmanUpgrade(ctx, s.Name), nil
	}
	recreate := services
	if len(services) > 0 {
		recreate = composepkg.WithDependents(s.Compose, services)
	}
	// Asked before anything changes: a stack stopped on purpose stays down.
	// Not one that crashed or failed to install: nothing runs there either,
	// and the update is what fixes it (outcome test: Change Version left a
	// failed install stopped).
	stopped := s.LeftStopped() && b.notRunning(ctx, s, recreate)
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		if more := extra(recreate, services); len(more) > 0 && !stopped {
			fmt.Fprintf(pw, "[fjord] also recreating %s: it depends on %s\n", strings.Join(more, ", "), strings.Join(services, ", "))
		}
		b.checkPullSpace(ctx, pw, servicesImages(s, services), false)
		seen := &lastBytes{}
		err := b.runNoticed(ctx, io.MultiWriter(pw, seen), s.Dir, "pulling the new images", "podman", append([]string{"compose", "pull"}, services...)...)
		// Some podman-compose versions exit 0 when a pull fails, others 125;
		// either way the output says why, and nothing has been replaced yet.
		if why := pullError(seen.String()); why != "" {
			fmt.Fprintf(pw, "\n[error] not updated: %s. Nothing was replaced: the stack keeps what it runs\n", why)
			return
		}
		if err != nil {
			fmt.Fprintf(pw, "\n[error] pull: %s. Nothing was replaced: the stack keeps what it runs\n", commandError(seen.String(), err))
			return
		}
		// A pull that succeeded may still have fetched an image this host
		// cannot run: podman says so in a WARNING and carries on. Checked on
		// the pulled image, not the warning text, and before the recreate --
		// the stack keeps the containers it has.
		if wrong := b.wrongPlatform(ctx, s, services); len(wrong) > 0 {
			fmt.Fprintf(pw, "\n%s\n[error] not recreating: the stack keeps what it runs\n", strings.Join(wrong, "\n"))
			return
		}
		// A stopped stack stays stopped: updating tailscale while it was down
		// brought it up. Its old containers go (fjord's own Stop leaves none),
		// so Start builds them from the image just pulled, not the old one.
		if stopped {
			b.forceRemoveStackContainers(ctx, pw, s, recreate)
			fmt.Fprintf(pw, "\n[fjord] updated and left stopped, as it was: Start runs the new image\n")
			return
		}
		started := time.Now()
		b.bringUp(ctx, pw, s, recreateAll, recreate)
		if b.verifyRecreated(ctx, pw, s, recreate, started, "updated", "on the image it had") {
			b.watchHealthy(ctx, pw, s, recreate, healthWindow, "the update")
		}
	}()
	return pr, nil
}

// notRunning reports whether none of the named services (all of them when
// services is empty) has a running container. Not knowing counts as running:
// an update that cannot ask podman does what it always did.
func (b *Backend) notRunning(ctx context.Context, s *stack.Stack, services []string) bool {
	cs, err := b.listStackContainers(ctx, s.Name)
	if err != nil {
		return false
	}
	for _, c := range ofServices(cs, services) {
		if c.State == "running" {
			return false
		}
	}
	return true
}

// Recreate replaces the named services (and what depends on them) with
// containers built from the stack's current config -- Apply after a Save. The
// same path as Update without the pull: a refused teardown (an open exec
// session) is force-removed and retried, each container is checked to be new,
// and the result is watched for the health window. Implements engine.Recreator.
func (b *Backend) Recreate(ctx context.Context, s *stack.Stack, services []string) (io.ReadCloser, error) {
	if isPersistentJail(s) {
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			if err := b.ApplyJailConfig(ctx, s, pw); err != nil {
				fmt.Fprintf(pw, "[error] %v\n", err)
			}
		}()
		return pr, nil
	}
	recreate := composepkg.WithDependents(s.Compose, services)
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		fmt.Fprintf(pw, "[fjord] applying the saved changes: recreating %s\n", strings.Join(recreate, ", "))
		started := time.Now()
		b.bringUp(ctx, pw, s, recreateAll, recreate)
		if !b.verifyRecreated(ctx, pw, s, recreate, started, "given the saved changes", "on its previous configuration") {
			return
		}
		// The rest of the stack next, recreating nothing: a plain up re-made
		// every container (podman-compose 1.5.0 tears all of them down when
		// any one's config hash differs from the file's, as every other one's
		// does now). The check last, so the next action can take over from it
		// -- a second Apply within the 30 s check was refused as busy.
		b.bringUp(ctx, pw, s, recreateNone, nil)
		b.watchHealthy(ctx, pw, s, recreate, healthWindow, "the update")
	}()
	return pr, nil
}

// extra is what all has that some does not.
func extra(all, some []string) []string {
	var out []string
	for _, a := range all {
		if !slices.Contains(some, a) {
			out = append(out, a)
		}
	}
	return out
}

// notRecreated lists the services (all of them when services is empty) whose
// container is older than since -- ones a recreate did not replace.
func (b *Backend) notRecreated(ctx context.Context, s *stack.Stack, services []string, since time.Time) []string {
	cs, err := b.listStackContainers(ctx, s.Name)
	if err != nil {
		return nil
	}
	var out []string
	for _, c := range ofServices(cs, services) {
		svc := composeService(c.Labels)
		// A second of slack: podman's timestamp and ours round differently.
		if svc != "" && c.Created.Before(since.Add(-time.Second)) && !slices.Contains(out, svc) {
			out = append(out, svc)
		}
	}
	return out
}

// verifyRecreated checks that every service an update meant to replace now
// runs a container created after the update began.
//
// podman-compose exits 0 when a recreate fails: it prints "has dependent
// containers" and "name already in use", starts the OLD container again, and
// reports success. The exit code cannot say whether an update happened, so
// the containers are asked instead. services empty = the whole stack.
func (b *Backend) verifyRecreated(ctx context.Context, pw *io.PipeWriter, s *stack.Stack, services []string, since time.Time, done, still string) bool {
	cs, err := b.listStackContainers(ctx, s.Name)
	if err != nil {
		fmt.Fprintf(pw, "\n[error] cannot confirm the update: %v\n", err)
		return false
	}
	ok := true
	if len(services) == 0 {
		for _, c := range cs {
			if svc := composeService(c.Labels); svc != "" && !slices.Contains(services, svc) {
				services = append(services, svc)
			}
		}
	}
	for _, svc := range services {
		found := false
		for _, c := range ofServices(cs, []string{svc}) {
			found = true
			// A second of slack: podman's timestamp and ours come from
			// different clocks' roundings, never from different hosts.
			if c.Created.Before(since.Add(-time.Second)) {
				fmt.Fprintf(pw, "\n[error] %s was not %s: it still runs the container from %s, %s\n",
					svc, done, c.Created.Local().Format("2006-01-02 15:04"), still)
				ok = false
			}
		}
		if !found {
			fmt.Fprintf(pw, "\n[error] %s has no container afterwards\n", svc)
			ok = false
		}
	}
	return ok
}

// healthWindow is how long an updated container must stay up to count as
// working. Long enough for an app that dies on a bad config or a failed
// migration to show it; short enough to wait through in the Output pane.
var healthWindow = 30 * time.Second

// containerHealth is the part of a container's inspect the health watch reads.
type containerHealth struct {
	RestartCount int `json:"RestartCount"`
	State        struct {
		Running   bool      `json:"Running"`
		ExitCode  int       `json:"ExitCode"`
		Error     string    `json:"Error"` // why podman could not start it
		StartedAt time.Time `json:"StartedAt"`
		Health    *struct {
			Status string `json:"Status"`
		} `json:"Health"` // absent without a HEALTHCHECK -- true of most images
	} `json:"State"`
}

func (b *Backend) inspectHealth(ctx context.Context, id string) (containerHealth, error) {
	var h containerHealth
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://d/v4.0.0/libpod/containers/"+url.PathEscape(id)+"/json", nil)
	if err != nil {
		return h, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return h, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return h, errContainerGone
	}
	if resp.StatusCode != http.StatusOK {
		return h, fmt.Errorf("inspect %s: %s", id, resp.Status)
	}
	return h, json.NewDecoder(resp.Body).Decode(&h)
}

// errContainerGone is podman saying the container does not exist. Anything
// else from an inspect (a timeout, a busy API) says nothing about the
// container: radarr on jupiter read "gone since the update" for two days
// because one inspect timed out while it ran fine.
var errContainerGone = errors.New("no such container")

// watchHealthy says whether updated containers stay up.
//
// "The update ran" is not "the app works": a new image that dies on its
// config, or on a migration, still recreates cleanly, and with restart:
// always it even reads "running" between crashes. So each recreated
// container is watched for a window: it fails if it stops, if it restarts
// (RestartCount or StartedAt moves), or if a HEALTHCHECK says unhealthy. The
// failure is an [error] line, which the UI reads as a failed update.
func (b *Backend) watchHealthy(ctx context.Context, pw *io.PipeWriter, s *stack.Stack, services []string, window time.Duration, after string) {
	cs, err := b.listStackContainers(ctx, s.Name)
	if err != nil {
		fmt.Fprintf(pw, "\n[error] cannot watch the containers after %s: %v\n", after, err)
		return
	}
	type watched struct {
		svc, id string
		ctr     libpodContainer
		first   containerHealth
		failed  bool
		unsure  int   // inspects in a row that answered nothing
		lastErr error // the last of them
	}
	var ws []*watched
	for _, c := range ofServices(cs, services) {
		h, err := b.inspectHealth(ctx, c.ID)
		if err != nil {
			continue
		}
		ws = append(ws, &watched{svc: composeService(c.Labels), id: c.ID, ctr: c, first: h})
	}
	if len(ws) == 0 {
		return
	}
	names := make([]string, len(ws))
	for i, w := range ws {
		names[i] = w.svc
	}
	fmt.Fprintf(pw, "\n%s%s stay%s up for %s\n", engine.WatchStartPrefix, strings.Join(names, ", "),
		map[bool]string{true: "s", false: ""}[len(ws) == 1], window)
	// Its own context, so ending the watch early cancels nothing else.
	wctx, stop := context.WithCancel(ctx)
	defer stop()
	engine.WatchStarted(ctx, stop)
	ended := func() bool {
		if wctx.Err() == nil || ctx.Err() != nil {
			return false
		}
		fmt.Fprintln(pw, engine.WatchEndedLine)
		return true
	}

	deadline := time.Now().Add(window)
	for {
		live := 0
		for _, w := range ws {
			if w.failed {
				continue
			}
			h, err := b.inspectHealth(wctx, w.id)
			if err != nil && !errors.Is(err, errContainerGone) {
				// No answer is not an answer: ask again next tick.
				w.unsure++
				w.lastErr = err
				live++
				continue
			}
			w.unsure = 0
			switch {
			case err != nil:
				fmt.Fprintf(pw, "[error] %s is gone since %s\n", w.svc, after)
				w.failed = true
			case !h.State.Running:
				fmt.Fprintf(pw, "[error] %s stopped after %s (exit code %d) -- see its logs\n", w.svc, after, h.State.ExitCode)
				w.failed = true
			case h.RestartCount > w.first.RestartCount || !h.State.StartedAt.Equal(w.first.State.StartedAt):
				fmt.Fprintf(pw, "[error] %s restarted since %s -- it is crash-looping; see its logs\n", w.svc, after)
				w.failed = true
			case h.State.Health != nil && h.State.Health.Status == "unhealthy":
				fmt.Fprintf(pw, "[error] %s reports unhealthy since %s\n", w.svc, after)
				w.failed = true
			default:
				live++
			}
		}
		if ended() {
			return
		}
		if live == 0 || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-wctx.Done():
			ended()
			return
		case <-time.After(2 * time.Second):
		}
	}
	// Never answered for the whole window: say so, but it is not a failed
	// update -- the container may be fine and podman merely slow.
	for _, w := range ws {
		if !w.failed && w.unsure > 0 && w.unsure*2 >= int(window/time.Second) {
			fmt.Fprintf(pw, "[warn] could not ask podman about %s while watching it (%v); check it on the page\n", w.svc, w.lastErr)
		}
	}
	// Staying up is not serving: s6 restarts a faulting service inside a
	// container whose RestartCount never moves. Ask the app at the end.
	for _, w := range ws {
		if w.failed {
			continue
		}
		state, detail := serviceHealthWithin(wctx, w.ctr, 0)
		if ended() {
			return
		}
		if state == "crashed" {
			if why, ok := strings.CutPrefix(detail, "the app keeps crashing: "); ok {
				fmt.Fprintf(pw, "[error] %s keeps crashing since %s: %s\n", w.svc, after, why)
			} else {
				fmt.Fprintf(pw, "[error] %s keeps crashing inside its container since %s -- see its logs\n", w.svc, after)
			}
			w.failed = true
		}
	}
	for _, w := range ws {
		if !w.failed {
			fmt.Fprintf(pw, "[fjord] %s has stayed up for %s\n", w.svc, window)
		}
	}
}

// Logs streams the stack's container logs, one `podman logs` per container
// merged with a "service |" prefix. NOT `compose logs`: the remote podman
// client (fjordd drives the host over the socket) refuses multiple containers
// ("logs does not support multiple containers when run remotely"). With follow
// it tails until ctx is cancelled (client disconnect kills the processes).
func (b *Backend) Logs(ctx context.Context, s *stack.Stack, tail int, follow bool, containers []string) (io.ReadCloser, error) {
	cs, listErr := b.listStackContainers(ctx, s.Name)
	names := containerNames(cs)
	// Narrow to the requested subset -- membership-checked against the stack's
	// own containers so the endpoint can't read arbitrary logs.
	if len(containers) > 0 {
		want := map[string]bool{}
		for _, c := range containers {
			want[c] = true
		}
		narrowed := names[:0:0]
		for _, n := range names {
			if want[n] {
				narrowed = append(narrowed, n)
			}
		}
		names = narrowed
	}
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		if listErr != nil {
			fmt.Fprintf(pw, "[fjord] cannot reach podman to list this stack's containers: %v\n", listErr)
			return
		}
		if len(names) == 0 {
			fmt.Fprintf(pw, "[fjord] no containers for this stack\n")
			return
		}
		fmt.Fprintf(pw, "$ podman logs --tail %d%s %s\n", tail, map[bool]string{true: " -f"}[follow], strings.Join(names, " "))
		var wg sync.WaitGroup
		var mu sync.Mutex
		project := strings.ToLower(s.Name) + "_"
		for _, name := range names {
			args := []string{"logs", "--tail", strconv.Itoa(tail)}
			if follow {
				args = append(args, "-f")
			}
			args = append(args, name)
			// Short service label: <project>_<service>_1 -> <service>.
			label := strings.TrimPrefix(name, project)
			if i := strings.LastIndex(label, "_"); i > 0 {
				label = label[:i]
			}
			if len(names) == 1 {
				label = "" // single container: no prefix noise
			}
			wg.Add(1)
			go func(label string, args []string) {
				defer wg.Done()
				cmd := exec.CommandContext(ctx, "podman", args...)
				out, err := cmd.StdoutPipe()
				if err != nil {
					return
				}
				cmd.Stderr = cmd.Stdout
				if cmd.Start() != nil {
					return
				}
				// bufio.Reader, not Scanner: a Scanner stops at its buffer
				// limit (a >1MB minified line) and leaves the pipe unread,
				// so Wait() below never returns.
				rd := bufio.NewReaderSize(out, 64*1024)
				for {
					line, err := rd.ReadString('\n')
					if line != "" {
						mu.Lock()
						if label != "" {
							fmt.Fprintf(pw, "%s | %s", label, line)
						} else {
							fmt.Fprint(pw, line)
						}
						if !strings.HasSuffix(line, "\n") {
							fmt.Fprint(pw, "\n")
						}
						mu.Unlock()
					}
					if err != nil {
						break
					}
				}
				cmd.Wait()
			}(label, args)
		}
		wg.Wait()
	}()
	return pr, nil
}

// runStreaming runs a command with stdout+stderr merged into w, blocking until
// it exits, after announcing the command as a "$ ..." header line. The backend
// -- not the UI -- is the source of truth for what's actually being run, so a
// different runtime's backend shows its own commands without UI changes.
func (b *Backend) runStreaming(ctx context.Context, w io.Writer, dir, name string, args ...string) error {
	fmt.Fprintf(w, "$ %s %s\n", name, strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, name, args...)
	engine.GracefulCancel(cmd, engine.DefaultCancelGrace)
	cmd.Dir = dir
	cmd.Stdout = w
	cmd.Stderr = w
	return cmd.Run()
}

// ofServices narrows a stack's containers to those services, by podman-compose's
// service label. An empty list is the whole stack.
func ofServices(cs []libpodContainer, services []string) []libpodContainer {
	if len(services) == 0 {
		return cs
	}
	var out []libpodContainer
	for _, c := range cs {
		if slices.Contains(services, composeService(c.Labels)) {
			out = append(out, c)
		}
	}
	return out
}

// recreate is which existing containers an up replaces.
type recreate int

const (
	// recreateChanged is podman-compose's own rule: all of them when any
	// one's config hash differs from the compose file's.
	recreateChanged recreate = iota
	// recreateAll replaces them whatever the hash says (--force-recreate).
	recreateAll
	// recreateNone only creates and starts what is missing (--no-recreate).
	recreateNone
)

// upArgs is the podman-compose command line for bringUp.
func upArgs(mode recreate, only []string) []string {
	args := []string{"--in-pod=false", "up", "-d"}
	// Never with a service list: podman-compose 1.5 then counts every service
	// NOT named as an orphan and deletes its container. Updating immich's
	// database would have removed its server, ML and redis. A whole-stack up
	// still clears services dropped from the compose.
	if len(only) == 0 {
		args = append(args, "--remove-orphans")
	}
	switch mode {
	case recreateAll:
		// podman-compose decides whether to recreate by comparing a hash of the
		// compose FILE, not the image: `up -d` after a pull leaves the existing
		// container in place and `podman start` then starts it on the old image.
		// An update that changes the tag edits the compose and so recreates by
		// itself; one that pulls a moved tag (:latest) does not, and silently
		// keeps running the image it already had.
		args = append(args, "--force-recreate")
	case recreateNone:
		args = append(args, "--no-recreate")
	}
	if len(only) > 0 {
		args = append(append(args, "--no-deps"), only...)
	}
	return args
}

// releaseOrphanAddresses frees addresses on the stack's networks still held
// by containers that no longer exist (see hostnet.ReleaseOrphans). Without
// the full list of containers nothing is freed: an unreadable list would make
// every reservation look orphaned.
func (b *Backend) releaseOrphanAddresses(ctx context.Context, pw io.Writer, s *stack.Stack) {
	// Every network any service is on. AttachedNetworks alone answers only
	// for a stack whose services agree, and gives nothing for one whose app
	// is on the LAN and its database on a private segment -- immich -- so
	// these releases never ran for any stack with a private network.
	perSvc := composepkg.ServiceAttachments(s.Compose)
	var nets []string
	for _, a := range composepkg.AttachedNetworks(s.Compose) {
		nets = append(nets, a.Network)
	}
	for _, byNet := range perSvc {
		for _, a := range byNet {
			nets = append(nets, a.Network)
		}
	}
	if len(nets) == 0 {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://d/v4.0.0/libpod/containers/json?all=true", nil)
	if err != nil {
		return
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var all []struct {
		ID string `json:"Id"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&all) != nil {
		return
	}
	live := map[string]bool{}
	for _, c := range all {
		live[c.ID] = true
	}
	isLive := func(id string) bool { return live[id] }
	// Addresses this stack pins first, with no age guard: they are its own,
	// and on a cni-epair that never releases they are still held by the
	// container a recreate just removed.
	for _, byNet := range perSvc {
		for _, a := range byNet {
			if a.IP != "" && hostnet.ReleaseAddress(a.Network, a.IP, isLive) {
				fmt.Fprintf(pw, "[fjord] released %s on %s for its own service: held by a removed container\n", a.IP, a.Network)
			}
		}
	}
	// This stack's containers that are not running: the only ones a failed
	// network setup can have left holding their own address.
	stopped := map[string]bool{}
	if cs, err := b.listStackContainers(ctx, s.Name); err == nil {
		for _, c := range cs {
			if c.State != "running" {
				stopped[c.ID] = true
			}
		}
	}
	seen := map[string]bool{}
	for _, n := range nets {
		if seen[n] {
			continue
		}
		seen[n] = true
		for _, addr := range hostnet.ReleaseOrphans(n, isLive, 2*time.Minute) {
			fmt.Fprintf(pw, "[fjord] released %s on %s: held by a container that no longer exists\n", addr, n)
		}
		for _, addr := range hostnet.ReleaseFailedAdds(n, func(id string) bool { return stopped[id] }) {
			fmt.Fprintf(pw, "[fjord] released %s on %s: a failed start left it reserved to the container now retrying\n", addr, n)
		}
	}
}
