package engine

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestGracefulCancelSendsSIGTERM(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Script installs a TERM trap, signals readiness, and waits until signaled.
	script := `trap 'echo CAUGHT_SIGTERM; exit 0' TERM; echo READY; sleep 30 & wait $!`
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	GracefulCancel(cmd, 2*time.Second)

	var out syncBuffer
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
