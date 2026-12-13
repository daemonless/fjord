package appjail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
	"gopkg.in/yaml.v3"
)

// directorFile returns the path to a stack's appjail-director.yml when the
// install materialized one, else "". Its presence is the per-stack switch onto
// the appjail-director path (multi-jail orchestration from a dbuild bundle);
// stacks without it stay on the legacy per-service `appjail oci run` path, so
// existing stacks are untouched.
func directorFile(s *stack.Stack) string {
	if s.Dir == "" {
		return ""
	}
	p := filepath.Join(s.Dir, "appjail-director.yml")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

// directorLocks serializes director runs per stack. Director takes its own
// project lock and a second concurrent run (Apply while a restart is still
// going) fails with ProjectLocked / exit 70 instead of waiting; queue them here.
var directorLocks sync.Map

func directorLock(dir string) *sync.Mutex {
	mu, _ := directorLocks.LoadOrStore(dir, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// runDirector runs one `appjail-director <args>` from the stack dir (so director
// finds appjail-director.yml, Makejail and .env -- which it auto-loads from the
// cwd, picking up DIRECTOR_PROJECT and every ${VAR} the bundle references).
// fjordd runs as root, so director's per-project state stays under one home for
// the life of the stack (up and down must run as the same user or director
// reports the project "not found"). Streams the command's output and returns
// its error. tolerateMissing turns a "Project not found" exit into success --
// tearing down an already-stopped stack is a normal delete, not an error, so
// it is reported as "nothing to tear down" rather than a raw non-zero exit.
func runDirector(ctx context.Context, w io.Writer, dir string, tolerateMissing bool, args ...string) error {
	_, err := runDirectorResult(ctx, w, dir, tolerateMissing, false, args...)
	return err
}

var removeStaleLock = os.Remove

func runDirectorResult(ctx context.Context, w io.Writer, dir string, tolerateMissing, quietFail bool, args ...string) ([]byte, error) {
	fmt.Fprintf(w, "$ appjail-director %s\n", strings.Join(args, " "))
	start := time.Now()
	out, err := directorOnce(ctx, w, dir, args)
	if err != nil {
		if lock := staleDirectorLock(out, dir); lock != "" {
			fmt.Fprintf(w, "[fjord] %s was left by a run that was stopped; removing it and running again\n", lock)
			if rmErr := removeStaleLock(lock); rmErr == nil {
				// Replace out so error classification below reflects only the rerun.
				out, err = directorOnce(ctx, w, dir, args)
			}
		}
	}
	if err != nil && tolerateMissing && bytes.Contains(out, []byte("Project not found")) {
		fmt.Fprintln(w, "[fjord] nothing to tear down (already stopped)")
		return out, nil
	}
	if err != nil {
		if bytes.Contains(out, []byte("ProjectLocked")) {
			err = fmt.Errorf("%w: %w", errProjectLocked, err)
		}
		if !quietFail {
			reportDirectorFailure(ctx, w, dir, args[0], start, err)
		}
	}
	return out, err
}

func reportDirectorFailure(ctx context.Context, w io.Writer, dir, action string, start time.Time, err error) {
	// [error], not [fjord]: the UI reads an action as failed only from an
	// [error] line, so this used to report a failed `up` as a success.
	fmt.Fprintf(w, "[error] appjail-director %s failed: %v\n", action, err)
	showDirectorLog(ctx, w, dir, start)
}

// directorOnce runs appjail-director once, streaming live -- `up` can pull
// and build for a while, and an empty Output panel until it finishes reads as
// "nothing happened" -- and returns a copy of what it printed.
func directorOnce(ctx context.Context, w io.Writer, dir string, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "appjail-director", args...)
	engine.GracefulCancel(cmd, engine.DefaultCancelGrace)
	cmd.Dir = dir
	cmd.Env = directorEnv(dir)
	var buf bytes.Buffer
	// One writer for both, so os/exec serializes the writes into buf.
	out := io.MultiWriter(w, &buf)
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	return buf.Bytes(), err
}

// directorLockFile is the lock a ProjectLocked refusal names.
var directorLockFile = regexp.MustCompile(`rm -f (/\S+/lock)\b`)

// staleDirectorLock is the lock file a ProjectLocked refusal names, when no
// appjail-director is running for this stack: fjordd runs one per stack at a
// time (directorLock), so the lock is left from a run that was killed -- an
// install past its deadline. Left alone it refused every up and down of the
// stack's name for good, a delete included, which then left its jails. ""
// when the refusal is not that, or a director is running here.
func staleDirectorLock(out []byte, dir string) string {
	if !bytes.Contains(out, []byte("ProjectLocked")) {
		return ""
	}
	m := directorLockFile.FindSubmatch(out)
	if m == nil || !strings.HasPrefix(string(m[1]), "/tmp/director/locks/") {
		return ""
	}
	if directorRunningIn(dir) {
		return ""
	}
	return string(m[1])
}

// directorRunningIn says an appjail-director process is working in dir (its
// cwd: director is always run from the stack's folder).
var directorRunningIn = func(dir string) bool {
	pids, _ := exec.Command("pgrep", "-f", "appjail-director").Output()
	for _, pid := range strings.Fields(string(pids)) {
		out, _ := exec.Command("procstat", "-h", "-f", pid).Output()
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) > 3 && f[2] == "cwd" && f[len(f)-1] == dir {
				return true
			}
		}
	}
	return false
}

// ansiColor matches the colour codes appjail writes into its logs.
var ansiColor = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// showDirectorLog prints the end of each log from the project's last run.
//
// Director writes why a service failed to its own log directory, not to
// stdout: on netlab `up` failed with nothing in the Output panel but a
// stream of "Creating ..." lines, and the reason -- "git(1) is not
// installed", from building a gh+ makejail -- was only in
// /root/.director/logs/<run>/<service>/makejail.log.
func showDirectorLog(ctx context.Context, w io.Writer, dir string, since time.Time) {
	cmd := exec.CommandContext(ctx, "appjail-director", "info")
	cmd.Dir = dir
	cmd.Env = directorEnv(dir)
	out, _ := cmd.CombinedOutput()
	logDir := ""
	for _, line := range strings.Split(string(out), "\n") {
		if l := strings.TrimSpace(line); strings.HasPrefix(l, "last log:") {
			logDir = strings.TrimSpace(strings.TrimPrefix(l, "last log:"))
		}
	}
	if logDir == "" {
		return
	}
	_ = filepath.WalkDir(logDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		// "last log" is the project's last run that logged, which is not
		// this one when director refused before starting (ProjectLocked):
		// a build log from hours before read as this failure's reason.
		if fi, err := d.Info(); err != nil || fi.ModTime().Before(since) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		lines := strings.Split(strings.TrimRight(ansiColor.ReplaceAllString(string(data), ""), "\n"), "\n")
		if len(lines) > 12 {
			lines = lines[len(lines)-12:]
		}
		fmt.Fprintf(w, "\n[fjord] %s:\n", path)
		for _, l := range lines {
			fmt.Fprintf(w, "  %s\n", l)
		}
		return nil
	})
}

// directorEnv is the environment director runs with: the daemon's, with HOME
// and PWD pinned so a daemon run behaves like an operator's shell in the stack
// dir. Under rc(8) fjordd starts with HOME=/ and no PWD: director kept its
// project state in /.director (invisible to a root shell, whose HOME is
// /root, which then reported the project "not found"), and the bundle's
// `template: !ENV '${PWD}/template.conf'` expanded to "//template.conf" on
// every rebuild. exec sets the cwd but never PWD -- that is a shell habit.
//
// DIRECTOR_PROJECT is the stack's name unless its .env says otherwise. A
// stack written in the editor has no .env, and director then makes up a new
// project name on every run: each `up` rebuilt every jail as a new project,
// and `down` found no project, so deleting the stack left its jails running.
func envDirectorProject(dir string) string {
	raw, _ := os.ReadFile(filepath.Join(dir, ".env"))
	return (&stack.Stack{Env: string(raw)}).EnvMap()["DIRECTOR_PROJECT"]
}

func directorProjectName(dir string) string {
	if p := envDirectorProject(dir); p != "" {
		return p
	}
	return filepath.Base(dir)
}

func directorEnv(dir string) []string {
	out := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "PWD=") && !strings.HasPrefix(kv, "DIRECTOR_PROJECT=") {
			out = append(out, kv)
		}
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		out = append(out, "HOME="+u.HomeDir)
	}
	if envDirectorProject(dir) == "" {
		out = append(out, "DIRECTOR_PROJECT="+filepath.Base(dir))
	}
	return append(out, "PWD="+dir)
}

// directorOp streams a sequence of director runs under the stack's lock. A
// failed step stops the sequence (no `up` after a failed `down`).
func directorOp(ctx context.Context, s *stack.Stack, steps ...func(io.Writer) error) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		mu := directorLock(s.Dir)
		mu.Lock()
		defer mu.Unlock()
		for _, step := range steps {
			if err := step(pw); err != nil {
				return
			}
		}
	}()
	return pr, nil
}

// directorUp brings the whole project up (director builds each jail from its
// Makejail, applies the oci: config, and starts it in dependency order). It is
// idempotent: an unchanged, already-running project is "Nothing to do.", so
// start-on-boot re-running Up never churns a running stack.
func directorUp(ctx context.Context, s *stack.Stack) (io.ReadCloser, error) {
	return directorOp(ctx, s, directorUpStep(ctx, s))
}

// directorDown tears the project down. `--destroy` removes the jails (not just
// stops them), matching podman-compose `down` and the legacy oci-run Down, so
// stackDelete never orphans a stopped-but-present jail. Up rebuilds from the
// Makejail. A missing project is tolerated (delete of an already-stopped stack).
func directorDown(ctx context.Context, s *stack.Stack) (io.ReadCloser, error) {
	jails := (&Backend{}).serviceJails(s)
	return directorOp(ctx, s, func(w io.Writer) error {
		return downDestroyAll(ctx, stackDir(s.Dir), w, jails)
	})
}

const (
	directorCreatedJailsFile  = ".director-jails"
	directorActiveProjectFile = ".director-project"
)

func readActiveProject(dir string) string {
	if dir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(dir, directorActiveProjectFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func writeActiveProject(dir, project string) error {
	if dir == "" || project == "" {
		return nil
	}
	return stack.WriteFileAtomic(filepath.Join(dir, directorActiveProjectFile), []byte(project+"\n"), 0o644)
}

func readCreatedJails(dir string) map[string]bool {
	out := make(map[string]bool)
	if dir == "" {
		return out
	}
	raw, err := os.ReadFile(filepath.Join(dir, directorCreatedJailsFile))
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if j := strings.TrimSpace(line); j != "" {
			out[j] = true
		}
	}
	return out
}

func writeCreatedJails(dir string, jails map[string]bool) error {
	if dir == "" {
		return nil
	}
	if len(jails) == 0 {
		_ = os.Remove(filepath.Join(dir, directorCreatedJailsFile))
		return nil
	}
	keys := make([]string, 0, len(jails))
	for j := range jails {
		if j != "" {
			keys = append(keys, j)
		}
	}
	if len(keys) == 0 {
		_ = os.Remove(filepath.Join(dir, directorCreatedJailsFile))
		return nil
	}
	sort.Strings(keys)
	data := []byte(strings.Join(keys, "\n") + "\n")
	return stack.WriteFileAtomic(filepath.Join(dir, directorCreatedJailsFile), data, 0o644)
}

func recordCreatedJails(dir string, jails []string) error {
	if dir == "" || len(jails) == 0 {
		return nil
	}
	created := readCreatedJails(dir)
	for _, j := range jails {
		if j != "" {
			created[j] = true
		}
	}
	return writeCreatedJails(dir, created)
}

func pruneAbsentCreatedJails(ctx context.Context, dir string, candidates []string) {
	created := readCreatedJails(dir)
	if len(created) == 0 {
		return
	}
	changed := false
	for _, j := range candidates {
		if !created[j] {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		err := exec.CommandContext(ctx, "appjail", "jail", "get", "--", j, "name").Run()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			delete(created, j)
			changed = true
		}
	}
	if changed {
		_ = writeCreatedJails(dir, created)
	}
}

func clearCreatedJails(dir string) {
	if dir == "" {
		return
	}
	_ = os.Remove(filepath.Join(dir, directorCreatedJailsFile))
	_ = os.Remove(filepath.Join(dir, directorActiveProjectFile))
}

var lookupDirectorProjects = directorProjects

func downDestroyAll(ctx context.Context, s stackDirs, w io.Writer, jails []svcJail) error {
	if ctx.Err() != nil {
		fmt.Fprintf(w, "[error] teardown stopped: %v\n", ctx.Err())
		return ctx.Err()
	}
	project := directorProjectName(s.Dir())
	prevProject := readActiveProject(s.Dir())
	ownedProjects := map[string]bool{project: true}
	if prevProject != "" {
		ownedProjects[prevProject] = true
	}
	owners := lookupDirectorProjects()
	created := readCreatedJails(s.Dir())
	var ownedFromState []string
	for jail, owner := range owners {
		if ownedProjects[owner] {
			ownedFromState = append(ownedFromState, jail)
		}
	}
	sort.Strings(ownedFromState)

	var prevErr error
	if prevProject != "" && prevProject != project {
		prevErr = downDestroyProject(ctx, s, prevProject, w)
		if ctx.Err() != nil {
			fmt.Fprintf(w, "[error] teardown stopped: %v\n", ctx.Err())
			return ctx.Err()
		}
		if errors.Is(prevErr, errProjectLocked) {
			return prevErr
		}
	}

	downErr := downDestroy(ctx, s, w)
	if ctx.Err() != nil {
		fmt.Fprintf(w, "[error] teardown stopped: %v\n", ctx.Err())
		return ctx.Err()
	}
	if errors.Is(downErr, errProjectLocked) {
		return downErr
	}
	remErr := destroyRemainingJails(ctx, w, ownedProjects, owners, jails, ownedFromState, created)
	if ctx.Err() != nil {
		fmt.Fprintf(w, "[error] teardown stopped: %v\n", ctx.Err())
		return ctx.Err()
	}
	if prevErr == nil && downErr == nil && remErr == nil {
		clearCreatedJails(s.Dir())
	}
	if remErr != nil {
		return remErr
	}
	if downErr != nil {
		return downErr
	}
	return prevErr
}

// directorRestart stops then starts in place. Plain `down` (no --destroy) keeps
// the built jails, so `up` restarts them without re-pulling the image. The down
// tolerates a missing project so restarting a stopped stack just brings it up.
func directorRestart(ctx context.Context, s *stack.Stack) (io.ReadCloser, error) {
	return directorOp(ctx, s,
		func(w io.Writer) error { return runDirector(ctx, w, s.Dir, true, "down") },
		directorUpStep(ctx, s))
}

// directorUpdate recreates the project with a fresh image pull: each
// service's image is pulled first, then `down --destroy` drops the jails and
// `up` rebuilds them from what was pulled.
func directorUpdate(ctx context.Context, s *stack.Stack, jails []svcJail) (io.ReadCloser, error) {
	return directorOp(ctx, s,
		func(w io.Writer) error { return pullNamedImages(ctx, w, jails) },
		func(w io.Writer) error {
			return downDestroyAll(ctx, stackDir(s.Dir), w, jails)
		},
		directorUpStep(ctx, s),
		func(w io.Writer) error { return checkJailsUp(ctx, w, jails) },
		func(w io.Writer) error { return watchJails(ctx, w, jails, healthWindow, "the update") })
}

// directorUpdateStopped is an update of a stack that is not running: the new
// images are pulled and any jail left from before is removed, so the next
// Start builds from what was pulled. Nothing is started.
func directorUpdateStopped(ctx context.Context, s *stack.Stack, jails []svcJail) (io.ReadCloser, error) {
	return directorOp(ctx, s,
		func(w io.Writer) error { return pullNamedImages(ctx, w, jails) },
		func(w io.Writer) error {
			for _, sj := range jails {
				if err := destroyJail(ctx, w, sj.jail); err != nil {
					fmt.Fprintf(w, "[error] %s: could not remove its jail %s: %v\n", sj.svc.Name, sj.jail, err)
					return err
				}
			}
			fmt.Fprintf(w, "\n[fjord] updated and left stopped, as it was: Start builds from the new image\n")
			return nil
		})
}

// directorUpdateServices rebuilds only the given services' jails.
//
// Director has no "rebuild this one" flag, but `up` creates any service whose
// jail is missing and leaves a running, unchanged one alone (proven on netlab
// 2026-10-04: the untouched jail kept its jid). So the jails are destroyed
// here and `up` puts them back from the images pulled first. Nothing is touched in
// the Makejail to force it: services that name no makejail: of their own all
// share that file, and director rebuilds every one of them when it is newer.
func directorUpdateServices(ctx context.Context, s *stack.Stack, jails []svcJail) (io.ReadCloser, error) {
	return directorOp(ctx, s,
		func(w io.Writer) error { return pullNamedImages(ctx, w, jails) },
		func(w io.Writer) error { return destroyOwnedSubsetJails(ctx, w, s, jails) },
		directorUpStep(ctx, s),
		func(w io.Writer) error { return checkJailsUp(ctx, w, jails) },
		func(w io.Writer) error { return watchJails(ctx, w, jails, healthWindow, "the update") })
}

// directorRecreate tears down and recreates either the whole director project
// (when fullProject is true, so project-level virtualnet/nat/options take
// effect) or only the named jails, without pulling images.
func directorRecreate(ctx context.Context, s *stack.Stack, jails []svcJail, fullProject bool) (io.ReadCloser, error) {
	names := make([]string, 0, len(jails))
	for _, sj := range jails {
		names = append(names, sj.svc.Name)
	}
	return directorOp(ctx, s,
		func(w io.Writer) error {
			if len(names) > 0 {
				fmt.Fprintf(w, "[fjord] applying the saved changes: recreating %s\n", strings.Join(names, ", "))
			}
			if fullProject {
				return downDestroyAll(ctx, stackDir(s.Dir), w, jails)
			}
			return destroyOwnedSubsetJails(ctx, w, s, jails)
		},
		directorUpStep(ctx, s),
		func(w io.Writer) error { return checkJailsUpAfter(ctx, w, jails, "applying changes") },
		func(w io.Writer) error { return watchJails(ctx, w, jails, healthWindow, "applying changes") })
}

// destroyOwnedSubsetJails removes each target jail unless director state shows
// another project owns it and this stack did not record creating it.
func destroyOwnedSubsetJails(ctx context.Context, w io.Writer, s *stack.Stack, jails []svcJail) error {
	owners := lookupDirectorProjects()
	created := readCreatedJails(s.Dir)
	project := directorProjectName(s.Dir)
	for _, sj := range jails {
		if owner := owners[sj.jail]; owner != "" && owner != project && !created[sj.jail] {
			fmt.Fprintf(w, "[warn] %s: skipping %s (owned by director project %s)\n", sj.svc.Name, sj.jail, owner)
			continue
		}
		if err := destroyJail(ctx, w, sj.jail); err != nil {
			fmt.Fprintf(w, "[error] %s: could not remove its jail %s: %v\n", sj.svc.Name, sj.jail, err)
			return err
		}
	}
	return nil
}

func checkJailsUp(ctx context.Context, w io.Writer, jails []svcJail) error {
	return checkJailsUpAfter(ctx, w, jails, "the update")
}

func checkJailsUpAfter(ctx context.Context, w io.Writer, jails []svcJail, after string) error {
	// Director exits 0 on "Nothing to do." as well; ask the jails.
	var down []string
	for _, sj := range jails {
		if exec.CommandContext(ctx, "appjail", "status", "-q", sj.jail).Run() != nil {
			down = append(down, sj.svc.Name)
		}
	}
	if len(down) > 0 {
		fmt.Fprintf(w, "[error] not running after %s: %s\n", after, strings.Join(down, ", "))
		return fmt.Errorf("not running: %s", strings.Join(down, ", "))
	}
	return nil
}

// pullNamedImages pulls the image each service is built from.
//
// Without it a rebuild reuses whatever the host already has and an update
// changes nothing. That was every sidecar (its own `from:`, no pull option),
// and every adopted stack: adopt writes a Makejail but no
// `container: args:--pull`, so buildah never pulled for those either. Pulled
// before anything is destroyed: a pull that fails leaves the stack as it runs.
func pullNamedImages(ctx context.Context, w io.Writer, jails []svcJail) error {
	seen := map[string]bool{}
	for _, sj := range jails {
		if sj.from == "" || seen[sj.from] || strings.Contains(sj.from, "@") {
			continue // a digest names one image for good: nothing newer to fetch
		}
		seen[sj.from] = true
		fmt.Fprintf(w, "$ buildah pull --policy always %s\n", sj.from)
		// --policy always: the default is "missing", which is satisfied by the
		// stale copy this is here to replace.
		cmd := exec.CommandContext(ctx, "buildah", "pull", "--policy", "always", sj.from)
		engine.GracefulCancel(cmd, engine.DefaultCancelGrace)
		cmd.Stdout, cmd.Stderr = w, w
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(w, "[error] pull %s (%s): %v -- nothing was changed\n", sj.from, sj.svc.Name, err)
			return err
		}
	}
	return nil
}

// jailsOf picks the named services out of a stack's, in the order asked.
func jailsOf(all []svcJail, services []string) ([]svcJail, error) {
	var out []svcJail
	for _, want := range services {
		found := false
		for _, sj := range all {
			if sj.svc.Name == want {
				out, found = append(out, sj), true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("no service %q in its appjail-director.yml", want)
		}
	}
	return out, nil
}

// destroyRemainingJails removes any jail positively owned by this stack —
// recorded under its director project state OR recorded in `.director-jails`
// when this stack's `up` created missing jails — that still exists after
// `down --destroy`, and clears its log directory. Jails attributed to another
// director project, services without an explicit `name:`, and unmanaged or
// `adopt replace: false` jails with no ownership evidence are skipped.
func destroyRemainingJails(ctx context.Context, w io.Writer, ownedProjects map[string]bool, owners map[string]string, jails []svcJail, ownedFromState []string, created map[string]bool) error {
	type cleanupTarget struct {
		svcName string
		jail    string
	}
	seen := make(map[string]bool, len(jails)+len(ownedFromState)+len(created))
	var targets []cleanupTarget
	for _, sj := range jails {
		if !sj.explicitName || sj.jail == "" || seen[sj.jail] {
			continue
		}
		seen[sj.jail] = true
		if owner, ok := owners[sj.jail]; ok && !ownedProjects[owner] {
			fmt.Fprintf(w, "[fjord] skipping jail %s (owned by director project %s)\n", sj.jail, owner)
			continue
		}
		if !ownedProjects[owners[sj.jail]] && !created[sj.jail] {
			continue
		}
		targets = append(targets, cleanupTarget{svcName: sj.svc.Name, jail: sj.jail})
	}
	for _, jail := range ownedFromState {
		if jail == "" || seen[jail] {
			continue
		}
		seen[jail] = true
		targets = append(targets, cleanupTarget{svcName: jail, jail: jail})
	}
	createdNames := make([]string, 0, len(created))
	for jail := range created {
		createdNames = append(createdNames, jail)
	}
	sort.Strings(createdNames)
	for _, jail := range createdNames {
		if jail == "" || seen[jail] {
			continue
		}
		seen[jail] = true
		if owner, ok := owners[jail]; ok && !ownedProjects[owner] {
			fmt.Fprintf(w, "[fjord] skipping jail %s (owned by director project %s)\n", jail, owner)
			continue
		}
		targets = append(targets, cleanupTarget{svcName: jail, jail: jail})
	}

	var firstErr error
	for _, t := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if owner, ok := owners[t.jail]; ok && !ownedProjects[owner] {
			fmt.Fprintf(w, "[fjord] skipping jail %s (owned by director project %s)\n", t.jail, owner)
			continue
		}
		if err := destroyJail(ctx, w, t.jail); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fmt.Fprintf(w, "[error] %s: could not remove leftover jail %s: %v\n", t.svcName, t.jail, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if ctx.Err() == nil {
			removeJailLogs(t.jail)
		}
	}
	return firstErr
}

// destroyJail stops and removes one jail, as director's own destroy does. A
// jail that does not exist is fine: `up` creates it either way.
func destroyJail(ctx context.Context, w io.Writer, jail string) error {
	if jail == "" {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if exec.CommandContext(ctx, "appjail", "jail", "get", "--", jail, "name").Run() != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	// Stopped before it is destroyed: destroying an OCI jail that is up
	// leaves its buildah layer flagged incomplete, and every podman and
	// buildah command on the host fails until it is repaired.
	if exec.CommandContext(ctx, "appjail", "status", "-q", jail).Run() == nil {
		if err := runAppjail(ctx, w, "stop", "--", jail); err != nil {
			return err
		}
	}
	var buf strings.Builder
	err := runAppjail(ctx, io.MultiWriter(w, &buf), "jail", "destroy", "-f", "--", jail)
	if err == nil {
		removeJailLogs(jail)
		return nil
	}
	if !containsBusyMount(buf.String()) {
		return err
	}
	cleared, ferr := forceUnmountJail(ctx, jail)
	if ferr != nil {
		fmt.Fprintf(w, "[fjord] %v\n", ferr)
	}
	if len(cleared) == 0 {
		return err
	}
	fmt.Fprintf(w, "[fjord] a volume was still mounted and would not come off; forced it and retrying: %s\n",
		strings.Join(cleared, ", "))
	if err := runAppjail(ctx, w, "jail", "destroy", "-f", "--", jail); err != nil {
		return err
	}
	removeJailLogs(jail)
	return nil
}

// runAppjail runs one `appjail <args>`, streaming its output without the
// colour codes appjail writes.
func runAppjail(ctx context.Context, w io.Writer, args ...string) error {
	fmt.Fprintf(w, "$ appjail %s\n", strings.Join(args, " "))
	out, err := exec.CommandContext(ctx, "appjail", args...).CombinedOutput()
	w.Write(ansiColor.ReplaceAll(out, nil))
	return err
}

// svcJail pairs a service (name + published ports, all Status/Logs need) with
// the jail that runs it.
type svcJail struct {
	svc          composepkg.Service
	jail         string
	explicitName bool
	// from is the image the service is built from: its own `from:`, else its
	// Makejail's `OPTION from=` at the tag it is given. "" when that cannot be
	// read here (a remote makejail, a reference with other variables).
	from string
}

// serviceJails lists a stack's services and their jails from its director
// spec: each service's `name:` IS its jail (whatever the user renamed it to
// in the editor), and ports come from its `expose:` options. A stack without
// a spec has no services to report.
func (b *Backend) serviceJails(s *stack.Stack) []svcJail {
	p := directorFile(s)
	if p == "" {
		return nil
	}
	return directorServices(p, s)
}

// directorServices parses appjail-director.yml into services + jails. expose
// values are `!ENV '${WEB_PORT}:6767 proto:tcp'` -- resolved against the
// stack's .env (read from disk when the in-memory stack lacks it).
func directorServices(path string, s *stack.Stack) []svcJail {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 {
		return nil
	}
	env := s.EnvMap()
	if len(env) == 0 {
		if raw, err := os.ReadFile(filepath.Join(s.Dir, ".env")); err == nil {
			env = (&stack.Stack{Env: string(raw)}).EnvMap()
		}
	}
	services := yamlMapValue(doc.Content[0], "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return nil
	}
	var out []svcJail
	for i := 0; i+1 < len(services.Content); i += 2 {
		key, body := services.Content[i].Value, services.Content[i+1]
		if body.Kind != yaml.MappingNode {
			continue
		}
		jail := key
		explicitName := false
		if n := yamlMapValue(body, "name"); n != nil && n.Value != "" {
			jail = n.Value
			explicitName = true
		}
		svc := composepkg.Service{Name: key}
		from := ""
		if opts := yamlMapValue(body, "options"); opts != nil && opts.Kind == yaml.SequenceNode {
			for _, item := range opts.Content {
				if item.Kind != yaml.MappingNode || len(item.Content) < 2 {
					continue
				}
				if item.Content[0].Value == "from" {
					from = composepkg.ExpandEnv(item.Content[1].Value, env)
				}
				if item.Content[0].Value != "expose" {
					continue
				}
				if p, ok := parseExpose(composepkg.ExpandEnv(item.Content[1].Value, env)); ok {
					svc.Ports = append(svc.Ports, p)
				}
			}
		}
		// A jail on its own LAN address has no `expose:` -- appjail refuses it
		// outright ("expose requires the following options: virtualnet"),
		// because there is no host port to forward. The compose still records
		// which port the app serves on, and Status needs it: without a port to
		// probe, health falls back to grepping the log for a crash, which
		// reports a perfectly healthy stack as crashed.
		if len(svc.Ports) == 0 {
			svc.Ports = composePortsFor(s, key, env)
		}
		if from == "" {
			makejail := ""
			if m := yamlMapValue(body, "makejail"); m != nil {
				makejail = composepkg.ExpandEnv(m.Value, env)
			}
			from = makejailImage(s, makejail, serviceTagArg(body, env))
		}
		out = append(out, svcJail{svc: svc, jail: jail, explicitName: explicitName, from: from})
	}
	return out
}

// serviceTagArg is the `tag` a service passes its Makejail (`arguments:
// - tag: <value>`), "" when it passes none.
func serviceTagArg(body *yaml.Node, env map[string]string) string {
	args := yamlMapValue(body, "arguments")
	if args == nil || args.Kind != yaml.SequenceNode {
		return ""
	}
	tag := ""
	for _, item := range args.Content {
		if item.Kind == yaml.MappingNode && len(item.Content) >= 2 && item.Content[0].Value == "tag" {
			tag = composepkg.ExpandEnv(item.Content[1].Value, env)
		}
	}
	return tag
}

// makejailImage is the image a Makejail-built service runs: the Makejail's
// `OPTION from=<repo>:${tag}`, with ${tag} the service's own tag argument,
// else the Makejail's `ARG tag=` default, else latest. The Makejail is the
// service's `makejail:` when it names a local file, else the stack's. The
// first `ARG tag=` counts, as for the update check (makejailTagDefault).
// "" -- nothing to pull -- for a remote makejail (gh+...), a reference left
// holding another variable, and a localhost/ image, which exists only on
// this host: pulling it fails, and that would refuse every update of a stack
// that used to rebuild fine from the local copy.
func makejailImage(s *stack.Stack, makejail, tagArg string) string {
	var body string
	switch {
	case makejail == "" || makejail == "Makejail":
		body = s.Makejail
		if body == "" {
			b, _ := os.ReadFile(filepath.Join(s.Dir, "Makejail"))
			body = string(b)
		}
	case strings.Contains(makejail, "+") || strings.Contains(makejail, "://"):
		return ""
	default:
		if !filepath.IsAbs(makejail) {
			makejail = filepath.Join(s.Dir, makejail)
		}
		b, _ := os.ReadFile(makejail)
		body = string(b)
	}
	ref, tag := "", ""
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if def, ok := strings.CutPrefix(line, "ARG tag="); ok && tag == "" {
			tag = unquote(strings.TrimSpace(def))
		}
		if r, ok := strings.CutPrefix(line, "OPTION from="); ok && ref == "" {
			ref = unquote(strings.TrimSpace(r))
		}
	}
	if tagArg != "" {
		tag = tagArg
	}
	if tag == "" {
		tag = "latest"
	}
	ref = strings.ReplaceAll(ref, "${tag}", tag)
	if ref == "" || strings.Contains(ref, "$") || strings.HasPrefix(ref, "localhost/") {
		return ""
	}
	return ref
}

// unquote drops one pair of matching quotes around a Makejail value.
func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

// composePortsFor returns the ports the stack's compose declares for one
// service. Only the container side is meaningful for a LAN-addressed jail --
// the app answers on its own address -- but the host side is kept so the UI
// shows the same number it would for a NAT'd jail.
func composePortsFor(s *stack.Stack, service string, env map[string]string) []composepkg.PortMap {
	if s == nil || s.Compose == "" {
		return nil
	}
	for _, svc := range composepkg.ParseServices(s.Compose, env) {
		if svc.Name == service {
			// Its own address is exactly when install stashes the ports, so
			// the stash is usually the only record (authelia on the LAN read
			// "crashed" for as long as its pre-redis crash stayed in the tail).
			if len(svc.Ports) == 0 {
				return svc.Stashed
			}
			return svc.Ports
		}
	}
	return nil
}

// parseExpose reads an appjail expose spec: "HOST:CONTAINER [proto:tcp|udp]"
// or a bare "PORT" (same port both sides).
func parseExpose(spec string) (composepkg.PortMap, bool) {
	fields := strings.Fields(spec)
	if len(fields) == 0 {
		return composepkg.PortMap{}, false
	}
	p := composepkg.PortMap{Proto: "tcp"}
	host, cont, found := strings.Cut(fields[0], ":")
	if !found {
		cont = host
	}
	var err error
	if p.Host, err = strconv.Atoi(host); err != nil {
		return p, false
	}
	if p.Container, err = strconv.Atoi(cont); err != nil {
		return p, false
	}
	for _, f := range fields[1:] {
		if v, ok := strings.CutPrefix(f, "proto:"); ok {
			p.Proto = v
		}
	}
	return p, true
}

// yamlMapValue returns the value node for key in a mapping node, or nil.
func yamlMapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}
