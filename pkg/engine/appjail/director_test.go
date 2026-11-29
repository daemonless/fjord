package appjail

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestParseExpose(t *testing.T) {
	cases := map[string]struct {
		host, cont int
		proto      string
	}{
		"17878:7878 proto:tcp": {17878, 7878, "tcp"},
		"53:53 proto:udp":      {53, 53, "udp"},
		"8080":                 {8080, 8080, "tcp"},
	}
	for spec, want := range cases {
		p, ok := parseExpose(spec)
		if !ok || p.Host != want.host || p.Container != want.cont || p.Proto != want.proto {
			t.Errorf("%q -> %+v ok=%v, want %+v", spec, p, ok, want)
		}
	}
	if _, ok := parseExpose("${WEB_PORT}:7878"); ok {
		t.Error("unresolved variable must not parse")
	}
}

// A director stack's jail names come from the spec's `name:` (as the user may
// have edited it), with ports resolved from .env -- not from compose.yaml.
func TestDirectorServicesUsesSpecNames(t *testing.T) {
	dir := t.TempDir()
	spec := "services:\n  radarr:\n    name: 104radarr\n    options:\n      - expose: !ENV '${WEB_PORT}:7878 proto:tcp'\n"
	os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("WEB_PORT=17878\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  radarr:\n    image: x\n"), 0o644)

	b := NewBackend()
	sj := b.serviceJails(&stack.Stack{Name: "104", Dir: dir})
	if len(sj) != 1 || sj[0].jail != "104radarr" || sj[0].svc.Name != "radarr" {
		t.Fatalf("unexpected services: %+v", sj)
	}
	if len(sj[0].svc.Ports) != 1 || sj[0].svc.Ports[0].Host != 17878 || sj[0].svc.Ports[0].Container != 7878 {
		t.Errorf("ports not resolved from .env: %+v", sj[0].svc.Ports)
	}
}

func TestDirectorEnvPinsPWDAndHome(t *testing.T) {
	t.Setenv("PWD", "/somewhere/else")
	t.Setenv("HOME", "/")
	var pwd, home string
	for _, kv := range directorEnv("/var/db/fjord/stacks/104") {
		if v, ok := strings.CutPrefix(kv, "PWD="); ok {
			pwd = v
		}
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			home = v
		}
	}
	if pwd != "/var/db/fjord/stacks/104" {
		t.Fatalf("PWD = %q, want the stack dir", pwd)
	}
	if home == "/" || home == "" {
		t.Fatalf("HOME = %q, want the user's real home", home)
	}
}

// A per-service update takes only the jails asked for, and refuses a name the
// spec does not have rather than rebuilding nothing and calling it done.
func TestJailsOf(t *testing.T) {
	all := []svcJail{
		{svc: composepkg.Service{Name: "app"}, jail: "s_app"},
		{svc: composepkg.Service{Name: "db"}, jail: "s_db"},
	}
	got, err := jailsOf(all, []string{"db"})
	if err != nil || len(got) != 1 || got[0].jail != "s_db" {
		t.Fatalf("db -> %+v, %v", got, err)
	}
	if _, err := jailsOf(all, []string{"db", "cache"}); err == nil || !strings.Contains(err.Error(), `"cache"`) {
		t.Fatalf("an unknown service must be refused by name, got %v", err)
	}
}

// A stack with no .env still gets one director project, named after it; a
// .env that names the project has the say.
func TestDirectorEnvNamesTheProject(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "t-native")
	os.MkdirAll(dir, 0o755)
	has := func(want string) bool {
		for _, kv := range directorEnv(dir) {
			if kv == want {
				return true
			}
		}
		return false
	}
	if !has("DIRECTOR_PROJECT=t-native") {
		t.Error("no .env: the project must be the stack's name")
	}
	os.WriteFile(filepath.Join(dir, ".env"), []byte("DIRECTOR_PROJECT=mine\n"), 0o600)
	if has("DIRECTOR_PROJECT=t-native") {
		t.Error(".env names the project: the environment must not override it")
	}
}

// A jail on its own LAN address has its ports stashed by install, and the
// health probe needs one: without it authelia read "crashed" while serving,
// because its pre-redis crash was still in the log tail.
func TestComposePortsForUsesTheStash(t *testing.T) {
	s := &stack.Stack{Compose: "services:\n  authelia-server:\n    image: x\n    x-fjord-published:\n      - 9091:9091\n  redis:\n    image: y\n"}
	got := composePortsFor(s, "authelia-server", nil)
	if len(got) != 1 || got[0].Container != 9091 {
		t.Fatalf("authelia-server ports = %+v, want the stashed 9091", got)
	}
	if got := composePortsFor(s, "redis", nil); len(got) != 0 {
		t.Fatalf("redis has none, got %+v", got)
	}
	s.Compose = "services:\n  app:\n    image: x\n    ports:\n      - 8080:80\n    x-fjord-published:\n      - 9999:9999\n"
	if got := composePortsFor(s, "app", nil); len(got) != 1 || got[0].Container != 80 {
		t.Fatalf("published ports win over a stale stash, got %+v", got)
	}
}

// Destroying a jail removes its log directory under /var/log/appjail/jails so
// a new jail created with the same name does not inherit the old jail's log.
func TestRemoveJailLogsClearsDeletedJailLog(t *testing.T) {
	old := jailLogRoot
	jailLogRoot = t.TempDir()
	defer func() { jailLogRoot = old }()

	logDir := filepath.Join(jailLogRoot, "radarr", "container")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "container.log"), []byte("old line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := latestLog("radarr"); got == "" {
		t.Fatal("expected latestLog to find log before removal")
	}
	removeJailLogs("radarr")
	if got := latestLog("radarr"); got != "" {
		t.Fatalf("latestLog after removeJailLogs = %q, want empty", got)
	}
}

// A service built from the Makejail is pulled before an update like one naming
// its own image. Adopt writes exactly this Makejail and no `args:--pull`, so
// without reading it an update of an adopted stack rebuilt from the copy the
// host already had and changed nothing.
func TestDirectorServicesReadsTheMakejailImage(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "Makejail"), []byte("# Makejail\n\nARG tag=1.2\n\nOPTION container=boot\nOPTION overwrite=force\nOPTION from=ghcr.io/example/app:${tag}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "Other.makejail"), []byte("OPTION from=\"ghcr.io/example/other:${tag}\"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "Local.makejail"), []byte("ARG tag=dev\nOPTION from=localhost/example/local:${tag}\n"), 0o644)
	abs := filepath.Join(t.TempDir(), "Abs.makejail")
	os.WriteFile(abs, []byte("ARG tag=9\nARG tag=10\nOPTION from=ghcr.io/example/abs:${tag}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("APP_TAG=3.0\n"), 0o600)
	spec := `services:
  plain:
    name: plain_j
    options:
      - container: 'args:--pull'
  pinned:
    name: pinned_j
    arguments:
      - tag: !ENV '${APP_TAG}'
  own:
    name: own_j
    options:
      - from: ghcr.io/example/redis:7
  other:
    name: other_j
    makejail: Other.makejail
  remote:
    name: remote_j
    makejail: gh+example/remote-makejail
  local:
    name: local_j
    makejail: Local.makejail
  abs:
    name: abs_j
    makejail: ` + abs + `
`
	os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644)

	got := map[string]string{}
	for _, sj := range NewBackend().serviceJails(&stack.Stack{Name: "app", Dir: dir}) {
		got[sj.svc.Name] = sj.from
	}
	want := map[string]string{
		"plain":  "ghcr.io/example/app:1.2",
		"pinned": "ghcr.io/example/app:3.0",
		"own":    "ghcr.io/example/redis:7",
		"other":  "ghcr.io/example/other:latest",
		"remote": "",
		"local":  "",
		"abs":    "ghcr.io/example/abs:9",
	}
	for svc, w := range want {
		if got[svc] != w {
			t.Errorf("%s: from = %q, want %q", svc, got[svc], w)
		}
	}
}

// isolateDirectorTest redirects jail logs and director project state away from
// host directories so teardown tests never read or mutate live ~/.director data.
func isolateDirectorTest(t *testing.T) {
	t.Helper()
	oldLogs := jailLogRoot
	jailLogRoot = t.TempDir()
	oldLookup := lookupDirectorProjects
	lookupDirectorProjects = func() map[string]string { return nil }
	t.Cleanup(func() {
		jailLogRoot = oldLogs
		lookupDirectorProjects = oldLookup
	})
}

// When `appjail-director up` aborts mid-way before saving project state, `down
// --destroy` exits with "Project not found" and directorDown still destroys
// any jail from the spec that was already created.
func TestDirectorDownDestroysLeftoverJailsWhenProjectNotFound(t *testing.T) {
	isolateDirectorTest(t)

	dir := t.TempDir()
	spec := "services:\n  postgres:\n    name: s_postgres\n  gitea:\n    name: s_gitea\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := recordCreatedJails(dir, []string{"s_postgres", "s_gitea"}); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	sentinel := filepath.Join(stateDir, "s_postgres")
	if err := os.WriteFile(sentinel, []byte("created\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	destroyLog := filepath.Join(stateDir, "destroyed.log")

	binDir := t.TempDir()
	directorScript := "#!/bin/sh\necho 'Project not found' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte(directorScript), 0o755); err != nil {
		t.Fatal(err)
	}
	appjailScript := `#!/bin/sh
STATE_DIR="` + stateDir + `"
DESTROY_LOG="` + destroyLog + `"
case "$1:$2:$3:$4:$5" in
  jail:get:--:*:name)
    [ -f "$STATE_DIR/$4" ] && exit 0 || exit 1
    ;;
  status:-q:*)
    exit 1
    ;;
  jail:destroy:-f:--:*)
    rm -f "$STATE_DIR/$5"
    printf '%s\n' "$5" >> "$DESTROY_LOG"
    exit 0
    ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	rc, err := directorDown(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown: %v", err)
	}
	outBytes, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	out := string(outBytes)

	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Errorf("leftover jail sentinel still exists after directorDown: %v", err)
	}
	logBytes, err := os.ReadFile(destroyLog)
	if err != nil {
		t.Fatalf("read destroyLog: %v", err)
	}
	destroyed := string(logBytes)
	if !strings.Contains(destroyed, "s_postgres") || strings.Contains(destroyed, "s_gitea") {
		t.Errorf("unexpected destroyed jails = %q, want only s_postgres", destroyed)
	}
	if _, err := os.Stat(filepath.Join(dir, directorCreatedJailsFile)); !os.IsNotExist(err) {
		t.Errorf("%s should be removed after clean directorDown, stat err=%v", directorCreatedJailsFile, err)
	}
	if !strings.Contains(out, "$ appjail jail destroy -f -- s_postgres") {
		t.Errorf("stream output missing jail destroy line:\n%s", out)
	}
	if strings.Contains(out, "[error]") {
		t.Errorf("unexpected [error] in stream output:\n%s", out)
	}
}

// When an aborted `up` leaves a partial project whose `down --destroy` fails
// with exit 66 on an uncreated service (without printing "Project not found"),
// directorDown retries with `--ignore-failed` and still destroys any leftover
// jail that director did not remove.
func TestDirectorDownRetriesIgnoreFailedOnPartialProjectFailure(t *testing.T) {
	isolateDirectorTest(t)

	dir := t.TempDir()
	spec := "services:\n  oksvc:\n    name: s_oksvc\n  badsvc:\n    name: s_badsvc\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	lookupDirectorProjects = func() map[string]string {
		return map[string]string{"s_oksvc": directorProjectName(dir)}
	}

	stateDir := t.TempDir()
	sentinel := filepath.Join(stateDir, "s_oksvc")
	if err := os.WriteFile(sentinel, []byte("up\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	directorCalls := filepath.Join(stateDir, "director.log")

	binDir := t.TempDir()
	directorScript := `#!/bin/sh
printf '%s\n' "$*" >> "` + directorCalls + `"
for a in "$@"; do
  if [ "$a" = "--ignore-failed" ]; then
    echo "Destroying badsvc (s_badsvc) ... FAIL!"
    echo "Destroying project ... Done."
    exit 0
  fi
done
echo "Destroying badsvc (s_badsvc) ... FAIL!"
exit 66
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte(directorScript), 0o755); err != nil {
		t.Fatal(err)
	}
	appjailScript := `#!/bin/sh
STATE_DIR="` + stateDir + `"
case "$1:$2:$3:$4:$5" in
  jail:get:--:*:name)
    [ -f "$STATE_DIR/$4" ] && exit 0 || exit 1
    ;;
  status:-q:*)
    exit 1
    ;;
  jail:destroy:-f:--:*)
    rm -f "$STATE_DIR/$5"
    exit 0
    ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	rc, err := directorDown(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown: %v", err)
	}
	outBytes, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	out := string(outBytes)

	callsBytes, err := os.ReadFile(directorCalls)
	if err != nil {
		t.Fatalf("read directorCalls: %v", err)
	}
	if !strings.Contains(string(callsBytes), "down --destroy --ignore-failed") {
		t.Errorf("expected retry with --ignore-failed, got calls:\n%s", callsBytes)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Errorf("leftover jail sentinel still exists after directorDown: %v", err)
	}
	if !strings.Contains(out, "--ignore-failed") || !strings.Contains(out, "$ appjail jail destroy -f -- s_oksvc") {
		t.Errorf("stream output missing expected retry or jail destroy:\n%s", out)
	}
	if strings.Contains(out, "[error]") {
		t.Errorf("recovered teardown must not emit [error]:\n%s", out)
	}
}

// Stale ProjectLocked on the first down --destroy attempt must not bleed into
// the rerun's classification when the rerun exits 66 on a partial project.
func TestDirectorDownStaleLockThenPartialFailureRecovers(t *testing.T) {
	isolateDirectorTest(t)

	oldRunning := directorRunningIn
	directorRunningIn = func(string) bool { return false }
	defer func() { directorRunningIn = oldRunning }()

	dir := t.TempDir()
	spec := "services:\n  oksvc:\n    name: s_oksvc\n  badsvc:\n    name: s_badsvc\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	lookupDirectorProjects = func() map[string]string {
		return map[string]string{"s_oksvc": directorProjectName(dir)}
	}

	stateDir := t.TempDir()
	lockPath := filepath.Join(stateDir, "stale.lock")
	if err := os.WriteFile(lockPath, []byte("locked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldRemoveLock := removeStaleLock
	removeStaleLock = func(got string) error {
		if got != "/tmp/director/locks/s/lock" {
			t.Errorf("removeStaleLock got %q, want /tmp/director/locks/s/lock", got)
		}
		return os.Remove(lockPath)
	}
	defer func() { removeStaleLock = oldRemoveLock }()

	sentinel := filepath.Join(stateDir, "s_oksvc")
	if err := os.WriteFile(sentinel, []byte("up\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	directorCalls := filepath.Join(stateDir, "director.log")

	binDir := t.TempDir()
	directorScript := `#!/bin/sh
printf '%s\n' "$*" >> "` + directorCalls + `"
for a in "$@"; do
  if [ "$a" = "--ignore-failed" ]; then
    echo "Destroying project ... Done."
    exit 0
  fi
done
if [ -f "` + lockPath + `" ]; then
  echo "ProjectLocked: rm -f /tmp/director/locks/s/lock"
  exit 70
fi
echo "Destroying badsvc (s_badsvc) ... FAIL!"
exit 66
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte(directorScript), 0o755); err != nil {
		t.Fatal(err)
	}
	appjailScript := `#!/bin/sh
STATE_DIR="` + stateDir + `"
case "$1:$2:$3:$4:$5" in
  jail:get:--:*:name)
    [ -f "$STATE_DIR/$4" ] && exit 0 || exit 1
    ;;
  status:-q:*)
    exit 1
    ;;
  jail:destroy:-f:--:*)
    rm -f "$STATE_DIR/$5"
    exit 0
    ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	rc, err := directorDown(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown: %v", err)
	}
	outBytes, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	out := string(outBytes)

	callsBytes, err := os.ReadFile(directorCalls)
	if err != nil {
		t.Fatalf("read directorCalls: %v", err)
	}
	if !strings.Contains(string(callsBytes), "down --destroy --ignore-failed") {
		t.Errorf("expected retry with --ignore-failed after stale lock rerun failed, got:\n%s", callsBytes)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Errorf("leftover jail sentinel still exists after recovery: %v", err)
	}
	if strings.Contains(out, "[error]") {
		t.Errorf("recovered teardown after stale lock must not emit [error]:\n%s", out)
	}
}

// Genuine ProjectLocked (another director process holds the lock) must fail
// without retrying --ignore-failed or destroying jails.
func TestDirectorDownGenuineProjectLockedSkipsCleanup(t *testing.T) {
	isolateDirectorTest(t)

	oldRunning := directorRunningIn
	directorRunningIn = func(string) bool { return true }
	defer func() { directorRunningIn = oldRunning }()

	dir := t.TempDir()
	spec := "services:\n  oksvc:\n    name: s_oksvc\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := recordCreatedJails(dir, []string{"s_oksvc"}); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	sentinel := filepath.Join(stateDir, "s_oksvc")
	if err := os.WriteFile(sentinel, []byte("up\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	directorCalls := filepath.Join(stateDir, "director.log")

	binDir := t.TempDir()
	directorScript := `#!/bin/sh
printf '%s\n' "$*" >> "` + directorCalls + `"
echo "ProjectLocked: rm -f /tmp/director/locks/active.lock"
exit 70
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte(directorScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	rc, err := directorDown(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown: %v", err)
	}
	outBytes, _ := io.ReadAll(rc)
	rc.Close()
	out := string(outBytes)

	callsBytes, _ := os.ReadFile(directorCalls)
	if strings.Contains(string(callsBytes), "--ignore-failed") {
		t.Errorf("genuine ProjectLocked must not retry with --ignore-failed:\n%s", callsBytes)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("genuine ProjectLocked must not destroy jail: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, directorCreatedJailsFile)); err != nil {
		t.Errorf("genuine ProjectLocked must preserve %s for retry: %v", directorCreatedJailsFile, err)
	}
	if !strings.Contains(out, "[error]") {
		t.Errorf("genuine ProjectLocked should report [error]:\n%s", out)
	}
}

// Cleanup skips services without an explicit name and skips jails owned by a
// different director project, while cleaning renamed jails owned by this project.
func TestDirectorDownSkipsUnnamedAndForeignProjectJails(t *testing.T) {
	oldLogs := jailLogRoot
	jailLogRoot = t.TempDir()
	defer func() { jailLogRoot = oldLogs }()

	oldLookup := lookupDirectorProjects
	lookupDirectorProjects = func() map[string]string {
		return map[string]string{
			"other_jail":  "other-stack",
			"my_old_jail": "s",
		}
	}
	defer func() { lookupDirectorProjects = oldLookup }()

	dir := t.TempDir()
	spec := "services:\n  unnamed:\n    options:\n      - from: x\n  foreign:\n    name: other_jail\n  unmanaged:\n    name: unmanaged_jail\n  mine:\n    name: my_jail\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("DIRECTOR_PROJECT=s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recordCreatedJails(dir, []string{"my_jail"}); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	for _, j := range []string{"unnamed", "other_jail", "unmanaged_jail", "my_jail", "my_old_jail"} {
		if err := os.WriteFile(filepath.Join(stateDir, j), []byte("exists\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	destroyLog := filepath.Join(stateDir, "destroyed.log")

	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte("#!/bin/sh\necho 'Project not found' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	appjailScript := `#!/bin/sh
STATE_DIR="` + stateDir + `"
DESTROY_LOG="` + destroyLog + `"
case "$1:$2:$3:$4:$5" in
  jail:get:--:*:name)
    [ -f "$STATE_DIR/$4" ] && exit 0 || exit 1
    ;;
  status:-q:*)
    exit 1
    ;;
  jail:destroy:-f:--:*)
    rm -f "$STATE_DIR/$5"
    printf '%s\n' "$5" >> "$DESTROY_LOG"
    exit 0
    ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	rc, err := directorDown(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown: %v", err)
	}
	outBytes, _ := io.ReadAll(rc)
	rc.Close()
	out := string(outBytes)

	logBytes, err := os.ReadFile(destroyLog)
	if err != nil {
		t.Fatalf("read destroyLog: %v", err)
	}
	destroyed := string(logBytes)
	if !strings.Contains(destroyed, "my_jail") || !strings.Contains(destroyed, "my_old_jail") {
		t.Errorf("expected both my_jail and my_old_jail destroyed, got %q", destroyed)
	}
	if strings.Contains(destroyed, "unnamed") || strings.Contains(destroyed, "other_jail") || strings.Contains(destroyed, "unmanaged_jail") {
		t.Errorf("must not destroy unnamed, foreign, or unmanaged jails, got %q", destroyed)
	}
	if !strings.Contains(out, "skipping jail other_jail (owned by director project other-stack)") {
		t.Errorf("expected foreign jail skip note in output:\n%s", out)
	}
}

func TestDirectorDownCancelledContextPreservesLogs(t *testing.T) {
	isolateDirectorTest(t)

	logFile := filepath.Join(jailLogRoot, "s_oksvc", "container", "container.log")
	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logFile, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	spec := "services:\n  oksvc:\n    name: s_oksvc\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := recordCreatedJails(dir, []string{"s_oksvc"}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rc, err := directorDown(ctx, &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown(cancel): %v", err)
	}
	outBytes, _ := io.ReadAll(rc)
	rc.Close()
	if !strings.Contains(string(outBytes), "[error] teardown stopped:") {
		t.Errorf("cancelled teardown must report [error] teardown stopped, got:\n%s", outBytes)
	}
	if _, err := os.Stat(logFile); err != nil {
		t.Errorf("cancelled context deleted live jail log: %v", err)
	}

	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	dlCtx, dlCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer dlCancel()
	rc, err = directorDown(dlCtx, &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown(deadline): %v", err)
	}
	dlBytes, _ := io.ReadAll(rc)
	rc.Close()
	if !strings.Contains(string(dlBytes), "[error] teardown stopped:") {
		t.Errorf("timed-out teardown must report [error] teardown stopped, got:\n%s", dlBytes)
	}
	if _, err := os.Stat(logFile); err != nil {
		t.Errorf("timed-out teardown deleted live jail log: %v", err)
	}
}

func TestDirectorDownDestroyJailFailureEmitsError(t *testing.T) {
	isolateDirectorTest(t)

	dir := t.TempDir()
	spec := "services:\n  oksvc:\n    name: s_oksvc\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := recordCreatedJails(dir, []string{"s_oksvc"}); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte("#!/bin/sh\necho 'Project not found' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	appjailScript := `#!/bin/sh
case "$1:$2:$3:$4:$5" in
  jail:get:--:*:name) exit 0 ;;
  status:-q:*) exit 1 ;;
  jail:destroy:-f:--:*) echo "permission denied"; exit 1 ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	rc, err := directorDown(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown: %v", err)
	}
	outBytes, _ := io.ReadAll(rc)
	rc.Close()
	if _, err := os.Stat(filepath.Join(dir, directorCreatedJailsFile)); err != nil {
		t.Errorf("failed destroyJail must preserve %s for retry: %v", directorCreatedJailsFile, err)
	}
	if !strings.Contains(string(outBytes), "[error]") {
		t.Errorf("destroyJail failure must emit [error]:\n%s", outBytes)
	}
}

// Adopting an existing unmanaged jail with replace: false writes its name into
// appjail-director.yml before any `up` runs. A subsequent down/delete hits
// "Project not found" and must leave the original jail untouched.
func TestDirectorDownSkipsUnownedAdoptedJailWhenProjectNotFound(t *testing.T) {
	isolateDirectorTest(t)

	dir := t.TempDir()
	spec := "services:\n  adopted:\n    name: adopted_jail\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	sentinel := filepath.Join(stateDir, "adopted_jail")
	if err := os.WriteFile(sentinel, []byte("original-jail\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	destroyLog := filepath.Join(stateDir, "destroyed.log")

	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte("#!/bin/sh\necho 'Project not found' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	appjailScript := `#!/bin/sh
STATE_DIR="` + stateDir + `"
DESTROY_LOG="` + destroyLog + `"
case "$1:$2:$3:$4:$5" in
  jail:get:--:*:name)
    [ -f "$STATE_DIR/$4" ] && exit 0 || exit 1
    ;;
  status:-q:*)
    exit 1
    ;;
  jail:destroy:-f:--:*)
    rm -f "$STATE_DIR/$5"
    printf '%s\n' "$5" >> "$DESTROY_LOG"
    exit 0
    ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	rc, err := directorDown(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown: %v", err)
	}
	outBytes, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if strings.Contains(string(outBytes), "[error]") {
		t.Errorf("unexpected [error] in stream output:\n%s", outBytes)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("unowned adopted jail was destroyed: %v", err)
	}
	if _, err := os.Stat(destroyLog); !os.IsNotExist(err) {
		t.Errorf("destroyLog should not exist for unowned jail, stat err=%v", err)
	}
}

// If a jail already exists before `up` runs (e.g. adopted without replace) and
// `appjail-director up` fails without taking ownership, directorUp must not
// record it in .director-jails, and directorDown must leave it alone.
func TestDirectorUpDoesNotClaimPreexistingJail(t *testing.T) {
	isolateDirectorTest(t)

	dir := t.TempDir()
	spec := "services:\n  adopted:\n    name: adopted_jail\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	sentinel := filepath.Join(stateDir, "adopted_jail")
	if err := os.WriteFile(sentinel, []byte("original-jail\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	directorScript := `#!/bin/sh
if [ "$1" = "up" ]; then
  echo "director up failed" >&2
  exit 1
fi
if [ "$1" = "down" ]; then
  echo "Project not found" >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte(directorScript), 0o755); err != nil {
		t.Fatal(err)
	}
	appjailScript := `#!/bin/sh
STATE_DIR="` + stateDir + `"
case "$1:$2:$3:$4:$5" in
  jail:get:--:*:name)
    [ -f "$STATE_DIR/$4" ] && exit 0 || exit 1
    ;;
  status:-q:*)
    exit 1
    ;;
  jail:destroy:-f:--:*)
    rm -f "$STATE_DIR/$5"
    exit 0
    ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	rc, err := directorUp(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorUp: %v", err)
	}
	_, _ = io.ReadAll(rc)
	rc.Close()

	if _, err := os.Stat(filepath.Join(dir, directorCreatedJailsFile)); !os.IsNotExist(err) {
		t.Errorf("pre-existing jail must not be recorded in %s, stat err=%v", directorCreatedJailsFile, err)
	}

	rc2, err := directorDown(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown: %v", err)
	}
	_, _ = io.ReadAll(rc2)
	rc2.Close()

	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("pre-existing jail was destroyed by directorDown: %v", err)
	}
}

// When `up` builds missing jails and fails mid-stack without saving director
// project state, .director-jails keeps only the jails that were actually
// created so a subsequent down/delete cleans them up without claiming unbuilt
// names.
func TestDirectorUpRecordsCreatedJailForPartialFailureCleanup(t *testing.T) {
	isolateDirectorTest(t)

	dir := t.TempDir()
	spec := "services:\n  postgres:\n    name: s_postgres\n  gitea:\n    name: s_gitea\n"
	if err := os.WriteFile(filepath.Join(dir, "appjail-director.yml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	pgSentinel := filepath.Join(stateDir, "s_postgres")
	destroyLog := filepath.Join(stateDir, "destroyed.log")

	binDir := t.TempDir()
	directorScript := `#!/bin/sh
if [ "$1" = "up" ]; then
  echo "created" > "` + pgSentinel + `"
  echo "failed building gitea" >&2
  exit 1
fi
if [ "$1" = "down" ]; then
  echo "Project not found" >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail-director"), []byte(directorScript), 0o755); err != nil {
		t.Fatal(err)
	}
	appjailScript := `#!/bin/sh
STATE_DIR="` + stateDir + `"
DESTROY_LOG="` + destroyLog + `"
case "$1:$2:$3:$4:$5" in
  jail:get:--:*:name)
    [ -f "$STATE_DIR/$4" ] && exit 0 || exit 1
    ;;
  status:-q:*)
    exit 1
    ;;
  jail:destroy:-f:--:*)
    rm -f "$STATE_DIR/$5"
    printf '%s\n' "$5" >> "$DESTROY_LOG"
    exit 0
    ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	rc, err := directorUp(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorUp: %v", err)
	}
	_, _ = io.ReadAll(rc)
	rc.Close()

	created := readCreatedJails(dir)
	if !created["s_postgres"] || created["s_gitea"] {
		t.Errorf("created jails after partial up = %v, want only s_postgres", created)
	}

	rc2, err := directorDown(t.Context(), &stack.Stack{Name: "s", Dir: dir})
	if err != nil {
		t.Fatalf("directorDown: %v", err)
	}
	_, _ = io.ReadAll(rc2)
	rc2.Close()

	if _, err := os.Stat(pgSentinel); !os.IsNotExist(err) {
		t.Errorf("created jail sentinel still exists after directorDown: %v", err)
	}
	logBytes, err := os.ReadFile(destroyLog)
	if err != nil {
		t.Fatalf("read destroyLog: %v", err)
	}
	if strings.TrimSpace(string(logBytes)) != "s_postgres" {
		t.Errorf("destroyed jails = %q, want s_postgres", string(logBytes))
	}
	if _, err := os.Stat(filepath.Join(dir, directorCreatedJailsFile)); !os.IsNotExist(err) {
		t.Errorf("%s should be removed after clean directorDown, stat err=%v", directorCreatedJailsFile, err)
	}
}
