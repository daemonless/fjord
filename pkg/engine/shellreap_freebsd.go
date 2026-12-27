//go:build freebsd

package engine

import (
	"os"
	"os/exec"
	"syscall"
)

func reapShellByEnv(shellEnv, jail string, _ int) {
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
