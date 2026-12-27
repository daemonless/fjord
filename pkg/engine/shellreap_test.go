package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestNewShellEnvUnique(t *testing.T) {
	a, b := NewShellEnv(), NewShellEnv()
	if !strings.HasPrefix(a, "FJORD_SHELL=") || len(a) != len("FJORD_SHELL=")+16 || a == b {
		t.Fatalf("NewShellEnv() = %q, %q", a, b)
	}
}

// A web shell's background children inherit its FJORD_SHELL=<token> in their
// environment; PidsWithEnv matches only that exact token and ignores pid 1 or
// other sessions.
func TestPidsWithEnv(t *testing.T) {
	psOut := `
    1 PATH=/sbin:/bin FJORD_SHELL=a1b2c3d4 /sbin/init
 4120 PATH=/sbin:/bin TERM=xterm-256color FJORD_SHELL=a1b2c3d4 /bin/sh
 4188 PATH=/sbin:/bin TERM=xterm-256color FJORD_SHELL=a1b2c3d4 sleep 300
 4201 PATH=/sbin:/bin TERM=xterm-256color FJORD_SHELL=a1b2c3d400 /bin/sh
 5012 PATH=/sbin:/bin sshd: root@pts/0 (sshd)
`
	got := PidsWithEnv(psOut, "FJORD_SHELL=a1b2c3d4")
	want := []int{4120, 4188}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PidsWithEnv = %v, want %v", got, want)
	}
}

func TestLoginShellCmdHonorsPasswdAndFallsBackCleanly(t *testing.T) {
	cmd := LoginShellCmd()
	if len(cmd) != 3 || cmd[0] != "/bin/sh" || cmd[1] != "-c" {
		t.Fatalf("LoginShellCmd() = %v", cmd)
	}
	check := exec.Command("/bin/sh", "-n")
	check.Stdin = strings.NewReader(cmd[2])
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("/bin/sh -n failed: %v\n%s", err, out)
	}

	dir := t.TempDir()
	fakeShell := filepath.Join(dir, "mybash")
	if err := os.WriteFile(fakeShell, []byte("#!/bin/sh\nprintf 'SHELL=%s ARG=%s HOME=%s\\n' \"$SHELL\" \"$1\" \"$HOME\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(dir, "roothome")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()

	// 1. Configured executable shell in /etc/passwd is exec'd with -l and SHELL exported.
	pw1 := filepath.Join(dir, "passwd1")
	if err := os.WriteFile(pw1, []byte(fmt.Sprintf("tester:*:%d:0:Test:%s:%s", uid, homeDir, fakeShell)), 0o644); err != nil {
		t.Fatal(err)
	}
	run1 := exec.Command("/bin/sh", "-c", loginShellScriptFor(pw1, "-l"))
	run1.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/"}
	out1, err := run1.CombinedOutput()
	if err != nil {
		t.Fatalf("run configured shell: %v (%s)", err, out1)
	}
	want1 := fmt.Sprintf("SHELL=%s ARG=-l HOME=%s", fakeShell, homeDir)
	if strings.TrimSpace(string(out1)) != want1 {
		t.Fatalf("got %q, want %q", strings.TrimSpace(string(out1)), want1)
	}

	// 2. nologin or missing shell binary falls back to /bin/sh cleanly.
	for _, badShell := range []string{"/usr/sbin/nologin", "/nonexistent/zsh"} {
		pwBad := filepath.Join(dir, "passwd-bad")
		if err := os.WriteFile(pwBad, []byte(fmt.Sprintf("tester:*:%d:0:Test:%s:%s\n", uid, homeDir, badShell)), 0o644); err != nil {
			t.Fatal(err)
		}
		runBad := exec.Command("/bin/sh", "-c", loginShellScriptFor(pwBad, "-c 'printf %s \"$SHELL\"'"))
		outBad, err := runBad.CombinedOutput()
		if err != nil {
			t.Fatalf("fallback for %s failed: %v (%s)", badShell, err, outBad)
		}
		if strings.TrimSpace(string(outBad)) != "/bin/sh" {
			t.Fatalf("fallback for %s got SHELL=%q, want /bin/sh", badShell, string(outBad))
		}
	}

	// Ensure POSIX test syntax (no -o operator inside [ ... ]).
	if strings.Contains(cmd[2], " -o ") {
		t.Fatalf("LoginShellCmd contains non-POSIX -o test operator:\n%s", cmd[2])
	}
}

func TestProcPidsWithEnv(t *testing.T) {
	procDir := t.TempDir()
	mkProc := func(pid, ns string, env []string) {
		pdir := filepath.Join(procDir, pid)
		nsDir := filepath.Join(pdir, "ns")
		if err := os.MkdirAll(nsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if ns != "" {
			if err := os.Symlink(ns, filepath.Join(nsDir, "pid")); err != nil {
				t.Fatal(err)
			}
		}
		data := strings.Join(env, "\x00") + "\x00"
		if err := os.WriteFile(filepath.Join(pdir, "environ"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// PID 1 is always ignored even if env matches.
	mkProc("1", "pid:[4026532200]", []string{"PATH=/bin", "FJORD_SHELL=deadbeef01020304"})
	// Matching PIDs in target namespace.
	mkProc("210", "pid:[4026532200]", []string{"TERM=xterm", "FJORD_SHELL=deadbeef01020304"})
	mkProc("215", "pid:[4026532200]", []string{"FJORD_SHELL=deadbeef01020304", "HOME=/root"})
	// Same env token in a different PID namespace.
	mkProc("310", "pid:[4026539999]", []string{"FJORD_SHELL=deadbeef01020304"})
	// Prefix-only token must not match.
	mkProc("410", "pid:[4026532200]", []string{"FJORD_SHELL=deadbeef0102030499"})
	// Non-numeric /proc entry must be skipped.
	if err := os.MkdirAll(filepath.Join(procDir, "self"), 0o755); err != nil {
		t.Fatal(err)
	}

	gotNS := procPidsWithEnv(procDir, "FJORD_SHELL=deadbeef01020304", "pid:[4026532200]")
	sort.Ints(gotNS)
	wantNS := []int{210, 215}
	if !reflect.DeepEqual(gotNS, wantNS) {
		t.Fatalf("procPidsWithEnv(ns) = %v, want %v", gotNS, wantNS)
	}

	gotAll := procPidsWithEnv(procDir, "FJORD_SHELL=deadbeef01020304", "")
	sort.Ints(gotAll)
	wantAll := []int{210, 215, 310}
	if !reflect.DeepEqual(gotAll, wantAll) {
		t.Fatalf("procPidsWithEnv(all) = %v, want %v", gotAll, wantAll)
	}
}
