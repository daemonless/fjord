//go:build linux

package lannet

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
)

// Answers reports whether something on iface's wire holds ip, and whether
// it could be checked at all. Uses iputils arping duplicate-address mode (-D)
// from 0.0.0.0 so probing never claims ip on the segment.
func Answers(ctx context.Context, iface, ip string) (held, checked bool) {
	if !CanCheck() || iface == "" {
		return false, false
	}
	bin := iputilsArping()
	err := exec.CommandContext(ctx, bin, "-D", "-q", "-c", "2", "-w", "2", "-I", iface, ip).Run()
	if err == nil {
		return false, true
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return true, true
	}
	return false, false
}

// CanCheck reports whether Answers can check anything on this host.
func CanCheck() bool { return iputilsArping() != "" }

var iputilsArping = sync.OnceValue(func() string {
	bin, err := exec.LookPath("arping")
	if err != nil {
		return ""
	}
	out, _ := exec.Command(bin, "-V").CombinedOutput()
	if !strings.Contains(string(out), "iputils") {
		return ""
	}
	return bin
})
