package doctor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The plugin is written only when it is exactly the pinned file; a wrong one
// never replaces what is there.
func TestInstallEpairChecksChecksum(t *testing.T) {
	good := []byte("#!/bin/sh\n# epair\n")
	sum := sha256.Sum256(good)
	served := good
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(served) }))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "libexec/cni/epair")
	oldURL, oldSum, oldDest := epairURL, epairSHA256, epairDest
	epairURL, epairSHA256, epairDest = srv.URL, hex.EncodeToString(sum[:]), dest
	t.Cleanup(func() { epairURL, epairSHA256, epairDest = oldURL, oldSum, oldDest })

	if err := installEpair(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("installed plugin: %v %v", info, err)
	}

	served = []byte("#!/bin/sh\nrm -rf /\n")
	if err := installEpair(context.Background(), io.Discard); err == nil {
		t.Fatal("a file that does not match the checksum was accepted")
	}
	if b, _ := os.ReadFile(dest); string(b) != string(good) {
		t.Errorf("a failed install replaced the working plugin: %q", b)
	}
}

func TestRestartPodmanServiceIfRunning(t *testing.T) {
	orig := epairService
	t.Cleanup(func() { epairService = orig })

	t.Run("stopped initially does nothing", func(t *testing.T) {
		var calls []string
		epairService = func(_ context.Context, _ io.Writer, args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			return errors.New("not running")
		}
		if err := restartPodmanServiceIfRunning(context.Background(), io.Discard); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !slices.Equal(calls, []string{"podman_service status"}) {
			t.Fatalf("calls = %v, want [podman_service status]", calls)
		}
	})

	t.Run("restart succeeds and stays running", func(t *testing.T) {
		var calls []string
		epairService = func(_ context.Context, _ io.Writer, args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			return nil
		}
		if err := restartPodmanServiceIfRunning(context.Background(), io.Discard); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"podman_service status", "podman_service restart", "podman_service status"}
		if !slices.Equal(calls, want) {
			t.Fatalf("calls = %v, want %v", calls, want)
		}
	})

	t.Run("restart leaves stopped then start recovers", func(t *testing.T) {
		var calls []string
		running := true
		epairService = func(_ context.Context, _ io.Writer, args ...string) error {
			cmd := strings.Join(args, " ")
			calls = append(calls, cmd)
			switch cmd {
			case "podman_service status":
				if !running {
					return errors.New("not running")
				}
				return nil
			case "podman_service restart":
				running = false
				return nil
			case "podman_service start":
				running = true
				return nil
			}
			return nil
		}
		var buf bytes.Buffer
		if err := restartPodmanServiceIfRunning(context.Background(), &buf); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{
			"podman_service status",
			"podman_service restart",
			"podman_service status",
			"podman_service start",
			"podman_service status",
		}
		if !slices.Equal(calls, want) {
			t.Fatalf("calls = %v, want %v", calls, want)
		}
		if !strings.Contains(buf.String(), "$ service podman_service start") {
			t.Errorf("expected start command logged, got %q", buf.String())
		}
	})

	t.Run("start fails returns error", func(t *testing.T) {
		running := true
		epairService = func(_ context.Context, _ io.Writer, args ...string) error {
			switch strings.Join(args, " ") {
			case "podman_service status":
				if !running {
					return errors.New("not running")
				}
				return nil
			case "podman_service restart":
				running = false
				return nil
			case "podman_service start":
				return errors.New("exit 1")
			}
			return nil
		}
		if err := restartPodmanServiceIfRunning(context.Background(), io.Discard); err == nil {
			t.Fatal("expected error when start fails")
		}
	})

	t.Run("still stopped after start returns error", func(t *testing.T) {
		running := true
		epairService = func(_ context.Context, _ io.Writer, args ...string) error {
			switch strings.Join(args, " ") {
			case "podman_service status":
				if !running {
					return errors.New("not running")
				}
				return nil
			case "podman_service restart":
				running = false
				return nil
			case "podman_service start":
				return nil
			}
			return nil
		}
		if err := restartPodmanServiceIfRunning(context.Background(), io.Discard); err == nil {
			t.Fatal("expected error when service remains stopped after start")
		}
	})
}
