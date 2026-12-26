package guest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
