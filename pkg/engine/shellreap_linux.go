//go:build linux

package engine

import (
	"fmt"
	"os"
	"syscall"
)

func reapShellByEnv(shellEnv, _ string, pid int) {
	var matchNS string
	if pid > 1 {
		if ns, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", pid)); err == nil {
			matchNS = ns
		}
	}
	self := os.Getpid()
	for _, p := range procPidsWithEnv("/proc", shellEnv, matchNS) {
		if p != self {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
	}
}
