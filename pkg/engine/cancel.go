package engine

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// DefaultCancelGrace is how long GracefulCancel waits after sending SIGTERM
// before Go escalates to SIGKILL.
const DefaultCancelGrace = 30 * time.Second

// GracefulCancel configures cmd so context cancellation sends SIGTERM instead
// of Go's default SIGKILL, giving tools like appjail-director and
// podman-compose a chance to run their cleanup handlers before escalation.
func GracefulCancel(cmd *exec.Cmd, grace time.Duration) {
	if grace <= 0 {
		grace = DefaultCancelGrace
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := cmd.Process.Signal(syscall.SIGTERM)
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = grace
}
