package doctor

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

// TestInstallSerializesRunAndRunOne verifies that Install acquires installMu
// before platform discovery and blocks concurrent Run/RunOne probes until
// Install finishes without self-deadlocking.
func TestInstallSerializesRunAndRunOne(t *testing.T) {
	orig := platformFn
	t.Cleanup(func() { platformFn = orig })

	inInstall := make(chan struct{})
	releaseInstall := make(chan struct{})
	var installingInPlatform atomic.Bool
	var overlap atomic.Bool
	var platformCalls atomic.Int32

	platformFn = func(cfg Config) platformInfo {
		call := platformCalls.Add(1)
		if call == 1 && !Installing() {
			installingInPlatform.Store(false)
		} else if call == 1 {
			installingInPlatform.Store(true)
		}
		return platformInfo{
			os:         "freebsd",
			mode:       "host",
			canInstall: true,
			checks: []Check{
				{
					ID:     "podman-storage",
					Name:   "podman image storage fits this disk",
					Engine: "podman",
					Probe: func(context.Context) (Status, string) {
						if Installing() {
							overlap.Store(true)
						}
						return OK, "driver vfs"
					},
					Install: func(ctx context.Context, w io.Writer) error {
						close(inInstall)
						select {
						case <-releaseInstall:
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					},
				},
			},
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	installDone := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		installDone <- Install(ctx, Config{Engines: []string{"podman"}}, "podman-storage", &out)
	}()

	select {
	case <-inInstall:
	case <-ctx.Done():
		t.Fatal("timed out waiting for Install to enter callback")
	}

	if !installingInPlatform.Load() {
		t.Fatal("Install called platformFn before marking Installing() / acquiring installMu")
	}

	runDone := make(chan Report, 1)
	go func() {
		runDone <- Run(ctx, Config{Engines: []string{"podman"}})
	}()

	runOneDone := make(chan Result, 1)
	go func() {
		r, ok := RunOne(ctx, Config{Engines: []string{"podman"}}, "podman-storage")
		if !ok {
			t.Error("RunOne returned ok=false")
		}
		runOneDone <- r
	}()

	// Run and RunOne must stay blocked while Install holds installMu.
	select {
	case <-runDone:
		t.Fatal("Run returned while Install was still running")
	case <-runOneDone:
		t.Fatal("RunOne returned while Install was still running")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseInstall)

	if err := <-installDone; err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if Installing() {
		t.Fatal("Installing() remained true after Install returned")
	}

	rep := <-runDone
	if len(rep.Checks) != 1 || rep.Checks[0].Status != OK {
		t.Fatalf("unexpected Run result: %+v", rep.Checks)
	}
	res := <-runOneDone
	if res.Status != OK {
		t.Fatalf("unexpected RunOne result: %+v", res)
	}
	if overlap.Load() {
		t.Fatal("Probe ran concurrently while Install held installMu")
	}
}
