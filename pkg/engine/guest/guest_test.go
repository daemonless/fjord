package guest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func isolatedToolDir(t *testing.T, tools ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range append([]string{"cat", "wc", "tr", "mkdir", "grep", "sed", "awk"}, tools...) {
		if p, err := exec.LookPath(name); err == nil {
			_ = os.Symlink(p, filepath.Join(dir, name))
		}
	}
	return dir
}

func TestScriptSyntaxValidPOSIX(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-n")
	cmd.Stdin = strings.NewReader(Script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("/bin/sh -n failed: %v\n%s", err, string(out))
	}
	keepCmd := exec.Command("/bin/sh", "-n")
	keepCmd.Stdin = strings.NewReader(KeepAliveLoop)
	if out, err := keepCmd.CombinedOutput(); err != nil {
		t.Fatalf("KeepAliveLoop /bin/sh -n failed: %v\n%s", err, string(out))
	}
}

func TestGuestDispatchViaStdinDoesNotLeakStdinToChild(t *testing.T) {
	fakeBin := isolatedToolDir(t)
	// Fake dnf that attempts to read stdin; must see immediate EOF (0 bytes)
	// rather than remaining lines of guest.sh.
	fakeDNF := filepath.Join(fakeBin, "dnf")
	script := "#!/bin/sh\nn=$(cat | wc -c | tr -d ' ')\nprintf 'dnf args=%s stdin=%s\\n' \"$*\" \"$n\"\n"
	if err := os.WriteFile(fakeDNF, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	args := ExecArgs("pkg-upgrade")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(Script)
	cmd.Env = []string{"PATH=" + fakeBin}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		t.Fatalf("pkg-upgrade failed: %v\n%s", err, buf.String())
	}
	got := buf.String()
	if !strings.Contains(got, "$ dnf upgrade -y\n") {
		t.Fatalf("missing clean header in output: %q", got)
	}
	if !strings.Contains(got, "dnf args=upgrade -y stdin=0") {
		t.Fatalf("unexpected child output: %q", got)
	}
}

func TestGuestInstallWithFakeAPT(t *testing.T) {
	fakeBin := isolatedToolDir(t)
	fakeApt := filepath.Join(fakeBin, "apt-get")
	aptScript := "#!/bin/sh\nprintf 'apt-get:%s\\n' \"$*\"\n"
	if err := os.WriteFile(fakeApt, []byte(aptScript), 0o755); err != nil {
		t.Fatal(err)
	}
	args := ExecArgs("pkg-install", "tmux", "git")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(Script)
	cmd.Env = []string{"PATH=" + fakeBin}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pkg-install failed: %v\n%s", err, string(out))
	}
	s := string(out)
	if !strings.Contains(s, "$ apt-get update && apt-get install -y -- tmux git\n") ||
		!strings.Contains(s, "--force-confold -- tmux git") {
		t.Fatalf("unexpected apt output: %q", s)
	}
}

func TestParsePackagesAndServices(t *testing.T) {
	pkgs := ParsePackages("zsh 5.9\ncurl 8.10.1-r0\n")
	if len(pkgs) != 2 || pkgs[0].Name != "curl" || pkgs[0].Version != "8.10.1-r0" || pkgs[1].Name != "zsh" {
		t.Fatalf("unexpected pkgs: %+v", pkgs)
	}
	svcs := ParseServices("rcctl nginx started\nrcd sshd running YES\n")
	if len(svcs) != 2 || svcs[0].Name != "nginx" || !svcs[0].Running || svcs[1].Name != "sshd" || !svcs[1].Enabled {
		t.Fatalf("unexpected svcs: %+v", svcs)
	}
}

func TestGuestRemoveAutoremovesAndProtectsPackageManager(t *testing.T) {
	fakeBin := isolatedToolDir(t)
	fakePkg := filepath.Join(fakeBin, "pkg")
	pkgScript := "#!/bin/sh\nprintf 'pkg:%s\\n' \"$*\"\n"
	if err := os.WriteFile(fakePkg, []byte(pkgScript), 0o755); err != nil {
		t.Fatal(err)
	}

	args := ExecArgs("pkg-remove", "firefox")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(Script)
	cmd.Env = []string{"PATH=" + fakeBin}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pkg-remove firefox failed: %v\n%s", err, out)
	}
	s := string(out)
	for _, want := range []string{"pkg:delete -y -- firefox", "pkg:autoremove -y", "pkg:clean -ay"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in output:\n%s", want, s)
		}
	}

	// Refuses removing pkg or root CA bundle packages once installed.
	for _, protected := range []string{"pkg", "ca_root_nss", "ca-certificates"} {
		badArgs := ExecArgs("pkg-remove", protected)
		badCmd := exec.Command(badArgs[0], badArgs[1:]...)
		badCmd.Stdin = strings.NewReader(Script)
		badCmd.Env = []string{"PATH=" + fakeBin}
		if badOut, err := badCmd.CombinedOutput(); err == nil || !strings.Contains(string(badOut), "refusing to remove") {
			t.Fatalf("expected refusal removing %s, got err=%v out=%q", protected, err, badOut)
		}
	}
}

func TestGuestPkgListDebianManualAndVoidHyphenated(t *testing.T) {
	// Debian dpkg-query + apt-mark showmanual filters out auto-installed deps and rc state.
	debBin := isolatedToolDir(t)
	dpkg := "#!/bin/sh\nprintf 'ii curl 8.5.0-2ubuntu10\\nrc oldpkg 1.0\\nii libfoo1 2.1\\nii git 1:2.43.0\\n'\n"
	aptMark := "#!/bin/sh\nprintf 'curl\\ngit\\noldpkg\\n'\n"
	if err := os.WriteFile(filepath.Join(debBin, "dpkg-query"), []byte(dpkg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(debBin, "apt-mark"), []byte(aptMark), 0o755); err != nil {
		t.Fatal(err)
	}
	args := ExecArgs("pkg-list")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(Script)
	cmd.Env = []string{"PATH=" + debBin}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("debian pkg-list failed: %v", err)
	}
	pkgs := ParsePackages(string(out))
	if len(pkgs) != 2 || pkgs[0].Name != "curl" || pkgs[1].Name != "git" {
		t.Fatalf("unexpected debian packages: %+v", pkgs)
	}

	// Void xbps-query -m preserves hyphenated package names like postgresql-16.
	voidBin := isolatedToolDir(t)
	xbps := "#!/bin/sh\nprintf 'postgresql-16-16.4_1\\ntmux-3.5a_1\\n'\n"
	if err := os.WriteFile(filepath.Join(voidBin, "xbps-query"), []byte(xbps), 0o755); err != nil {
		t.Fatal(err)
	}
	vcmd := exec.Command(args[0], args[1:]...)
	vcmd.Stdin = strings.NewReader(Script)
	vcmd.Env = []string{"PATH=" + voidBin}
	vout, err := vcmd.Output()
	if err != nil {
		t.Fatalf("void pkg-list failed: %v", err)
	}
	vpkgs := ParsePackages(string(vout))
	if len(vpkgs) != 2 || vpkgs[0].Name != "postgresql-16" || vpkgs[0].Version != "16.4_1" || vpkgs[1].Name != "tmux" {
		t.Fatalf("unexpected void packages: %+v", vpkgs)
	}
}

func TestGuestFreeBSDSvcListSkipsPkgTriggersAndNostart(t *testing.T) {
	root := t.TempDir()
	for _, sub := range []string{"etc", "usr/sbin", "usr/local/etc/rc.d"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "etc/rc.subr"), []byte("# rc.subr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/rc.conf"), []byte("nginx_enable=\"YES\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	serviceBin := filepath.Join(root, "usr/sbin/service")
	serviceScript := `#!/bin/sh
svc="$1"; op="$2"
case "$op" in
  rcvar) echo "${svc}_enable=\"NO\"" ;;
  onestatus) [ "$svc" = "nginx" ] && exit 0; exit 1 ;;
esac
`
	if err := os.WriteFile(serviceBin, []byte(serviceScript), 0o755); err != nil {
		t.Fatal(err)
	}

	rcFiles := map[string]string{
		"nginx":        "#!/bin/sh\n# PROVIDE: nginx\n",
		"pkg_triggers": "#!/bin/sh\n# PROVIDE: pkg_triggers\n",
		"oneshot_prep": "#!/bin/sh\n# PROVIDE: oneshot_prep\n# KEYWORDS: nojail nostart\n",
		"bar_keep":     "#!/bin/sh\n# PROVIDE: bar_keep\n# KEYWORDS: shutdown nostart_custom\n",
	}
	for name, body := range rcFiles {
		if err := os.WriteFile(filepath.Join(root, "usr/local/etc/rc.d", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	fakeBin := isolatedToolDir(t, "basename")
	args := ExecArgs("svc-list")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(Script)
	cmd.Env = []string{"PATH=" + fakeBin, "FJORD_GUEST_ROOT=" + root}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("svc-list failed: %v", err)
	}
	svcs := ParseServices(string(out))
	if len(svcs) != 2 {
		t.Fatalf("got %d services (%+v), want 2 (nginx, bar_keep)", len(svcs), svcs)
	}
	if svcs[0].Name != "bar_keep" || svcs[0].Running || svcs[0].Enabled {
		t.Fatalf("unexpected bar_keep entry: %+v", svcs[0])
	}
	if svcs[1].Name != "nginx" || !svcs[1].Running || !svcs[1].Enabled {
		t.Fatalf("unexpected nginx entry: %+v", svcs[1])
	}
}

func TestParseServicesRcctlTakesPrecedenceOverRcd(t *testing.T) {
	// Order 1: rcctl before rcd (exact order emitted by cmd_svc_list on base-rcd images).
	svcs1 := ParseServices("rcctl nginx started\nrcd nginx stopped NO\n")
	if len(svcs1) != 1 || svcs1[0].Name != "nginx" || !svcs1[0].Running || !svcs1[0].Enabled {
		t.Fatalf("rcctl-first precedence failed: %+v", svcs1)
	}
	// Order 2: rcd before rcctl still yields rcctl.
	svcs2 := ParseServices("rcd nginx stopped NO\nrcctl nginx started\n")
	if len(svcs2) != 1 || svcs2[0].Name != "nginx" || !svcs2[0].Running || !svcs2[0].Enabled {
		t.Fatalf("rcd-first precedence failed: %+v", svcs2)
	}
}

func TestGuestSvcControlDetachesBackgroundDaemonFDs(t *testing.T) {
	root := t.TempDir()
	initDir := filepath.Join(root, "etc", "init.d")
	if err := os.MkdirAll(initDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(root, "bg.pid")
	// Fake init script that spawns a background child inheriting stdout/stderr
	// without closing them; cmd_svc_control must not hang waiting for the pipe.
	initScript := "#!/bin/sh\n" +
		"echo \"starting bgdaemon ($1)\"\n" +
		"sleep 30 &\n" +
		"echo $! > " + pidFile + "\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(initDir, "bgdaemon"), []byte(initScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	fakeBin := isolatedToolDir(t, "sleep", "rm", "mktemp")
	args := ExecArgs("svc-control", "bgdaemon", "start")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(Script)
	cmd.Env = []string{"PATH=" + fakeBin, "FJORD_GUEST_ROOT=" + root}

	done := make(chan struct{})
	var out []byte
	var runErr error
	go func() {
		out, runErr = cmd.CombinedOutput()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		t.Fatal("svc-control hung waiting on backgrounded daemon stdout/stderr FDs")
	}
	if runErr != nil {
		t.Fatalf("svc-control failed: %v\n%s", runErr, string(out))
	}
	if !strings.Contains(string(out), "starting bgdaemon (start)") {
		t.Fatalf("missing daemon output: %q", string(out))
	}
}

func TestGuestFreeBSDPkgbaseFilteringAndRemovalRefusal(t *testing.T) {
	fakeBin := isolatedToolDir(t)
	fakePkg := filepath.Join(fakeBin, "pkg")
	// Simulates a FreeBSD 15 pkgbase jail with zero user-installed packages:
	// only FreeBSD-* base packages (auto=0) and an auto-installed dependency (auto=1).
	pkgScript := `#!/bin/sh
if [ "$1" = "-N" ]; then exit 0; fi
if [ "$1" = "query" ]; then
  printf '0 FreeBSD-runtime 15.0\n0 FreeBSD-clibs 15.0\n1 libfoo 1.2.3\n'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(fakePkg, []byte(pkgScript), 0o755); err != nil {
		t.Fatal(err)
	}

	args := ExecArgs("pkg-list")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(Script)
	cmd.Env = []string{"PATH=" + fakeBin}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("pkg-list failed: %v", err)
	}
	if pkgs := ParsePackages(string(out)); len(pkgs) != 0 {
		t.Fatalf("expected empty package list on pkgbase-only jail, got %+v", pkgs)
	}

	// FreeBSD-* removal must be refused with non-zero exit code.
	rmArgs := ExecArgs("pkg-remove", "FreeBSD-runtime")
	rmCmd := exec.Command(rmArgs[0], rmArgs[1:]...)
	rmCmd.Stdin = strings.NewReader(Script)
	rmCmd.Env = []string{"PATH=" + fakeBin}
	if rmOut, err := rmCmd.CombinedOutput(); err == nil || !strings.Contains(string(rmOut), "refusing to remove") {
		t.Fatalf("expected refusal removing FreeBSD-runtime, got err=%v out=%q", err, string(rmOut))
	}
}

func TestGuestSvcEnableSystemdWithoutPID1ReturnsClearError(t *testing.T) {
	root := t.TempDir()
	fakeBin := isolatedToolDir(t)
	fakeSystemctl := filepath.Join(fakeBin, "systemctl")
	if err := os.WriteFile(fakeSystemctl, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	args := ExecArgs("svc-enable", "nginx", "YES")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(Script)
	cmd.Env = []string{"PATH=" + fakeBin, "FJORD_GUEST_ROOT=" + root}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected error enabling service without systemd PID 1, got output: %q", string(out))
	}
	if !strings.Contains(string(out), "systemd is not running as PID 1") {
		t.Fatalf("expected clear systemd PID 1 error, got: %q", string(out))
	}
}
