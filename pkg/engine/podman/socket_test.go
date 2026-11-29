package podman

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestSharedSocketClientReusesConnections(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "podman.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	var accepts atomic.Int32
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v4.0.0/libpod/_ping":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("OK"))
			case "/v4.0.0/libpod/info":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"host":{"networkBackend":"cni"}}`))
			case "/v4.0.0/libpod/networks/json":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[]`))
			case "/v4.0.0/libpod/containers/json":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[]`))
			default:
				http.NotFound(w, r)
			}
		}),
		ConnState: func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				accepts.Add(1)
			}
		},
	}
	go srv.Serve(ln)
	defer srv.Close()

	t.Setenv("FJORD_PODMAN_SOCKET", sock)
	t.Cleanup(func() {
		sharedClientMu.Lock()
		if sharedClient != nil {
			sharedClient.CloseIdleConnections()
			sharedClient = nil
			sharedClientPath = ""
		}
		sharedClientMu.Unlock()
	})

	ctx := context.Background()
	for i := range 25 {
		if err := Ping(ctx); err != nil {
			t.Fatalf("Ping #%d: %v", i, err)
		}
		_ = DNSContainers(ctx)
	}
	if got := accepts.Load(); got > 4 {
		t.Fatalf("expected pooled socket reuse (<= 4 connections for 75 requests), got %d new connections", got)
	}
}
