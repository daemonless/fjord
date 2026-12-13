package engine

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestGracefulCancelSendsSIGTERM(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Script installs a TERM trap, signals readiness, and waits until signaled.
	script := `trap 'echo CAUGHT_SIGTERM; exit 0' TERM; echo READY; sleep 30 & wait $!`
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	GracefulCancel(cmd, 2*time.Second)

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), "READY") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "READY") {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("script never printed READY; out=%q", out.String())
	}

	cancel()
	_ = cmd.Wait()

	if !strings.Contains(out.String(), "CAUGHT_SIGTERM") {
		t.Fatalf("expected SIGTERM trap to run on cancel, got out=%q", out.String())
	}
}
