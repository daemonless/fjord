package engine

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// LoginShellCmd returns a POSIX /bin/sh invocation that looks up the current
// user's login shell in /etc/passwd (so `chsh -s` persists across reconnects),
// exports SHELL/HOME/USER, moves from `/` into the user's home directory, and
// execs the resolved shell with `-l` (falling back safely to /bin/sh when
// /etc/passwd is missing, points to nologin/false, or names an absent binary).
func LoginShellCmd() []string {
	return []string{"/bin/sh", "-c", loginShellScriptFor("/etc/passwd", "-l")}
}

func loginShellScriptFor(passwdPath, loginFlag string) string {
	execTail := `exec "$sh_bin"`
	if loginFlag != "" {
		execTail = `exec "$sh_bin" ` + loginFlag
	}
	return fmt.Sprintf(`u=$(id -u 2>/dev/null || echo 0)
pw_file=%q
sh_bin=""
home_dir=""
user_name=""
if [ -r "$pw_file" ]; then
	while IFS=: read -r pw_name _ pw_uid _ _ pw_home pw_shell || [ -n "$pw_name" ]; do
		if [ "$pw_uid" = "$u" ]; then
			user_name="$pw_name"
			home_dir="$pw_home"
			sh_bin="$pw_shell"
			break
		fi
	done < "$pw_file"
fi
case "$sh_bin" in
	""|*/nologin|*/false) sh_bin="" ;;
	/*) [ -x "$sh_bin" ] || sh_bin="" ;;
	*)
		found=""
		for d in /usr/local/bin /bin /usr/bin; do
			if [ -x "$d/$sh_bin" ]; then
				found="$d/$sh_bin"
				break
			fi
		done
		sh_bin="$found"
		;;
esac
[ -n "$sh_bin" ] || sh_bin=/bin/sh
export SHELL="$sh_bin"
if [ -n "$user_name" ] && [ -z "${USER:-}" ]; then
	export USER="$user_name" LOGNAME="$user_name"
fi
if [ -n "$home_dir" ] && [ -z "${HOME:-}" -o "${HOME:-}" = "/" ]; then
	export HOME="$home_dir"
fi
if [ "$(pwd 2>/dev/null)" = "/" ] && [ -n "$home_dir" ] && [ -d "$home_dir" ]; then
	cd "$home_dir" 2>/dev/null || true
fi
%s`, passwdPath, execTail)
}

// NewShellEnv returns a unique FJORD_SHELL=<hex> environment assignment tagged
// onto an interactive shell session so Close can reap background children the
// shell spawned inside the jail.
func NewShellEnv() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "FJORD_SHELL=" + hex.EncodeToString(b[:])
}

// ReapShellByEnv kills any process on a FreeBSD host (optionally scoped to
// jail) whose environment or command carries shellEnv. Background jobs started
// from a web shell survive the shell's own exit and hold the jail or podman
// exec session open until reaped.
func ReapShellByEnv(shellEnv, jail string) {
	if shellEnv == "" || runtime.GOOS != "freebsd" {
		return
	}
	args := []string{"-ax", "-e", "-o", "pid=", "-o", "command="}
	if jail != "" {
		args = []string{"-ax", "-e", "-J", jail, "-o", "pid=", "-o", "command="}
	}
	out, err := exec.Command("/bin/ps", args...).Output()
	if err != nil {
		return
	}
	self := os.Getpid()
	for _, pid := range PidsWithEnv(string(out), shellEnv) {
		if pid != self {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// PidsWithEnv parses `ps -ax -e -o pid= -o command=` output and returns every
// PID (> 1) whose whitespace-separated tokens include shellEnv.
func PidsWithEnv(psOut, shellEnv string) []int {
	if shellEnv == "" {
		return nil
	}
	var pids []int
	for _, line := range strings.Split(psOut, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 1 {
			continue
		}
		for _, tok := range fields[1:] {
			if tok == shellEnv {
				pids = append(pids, pid)
				break
			}
		}
	}
	return pids
}
