package podman

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSocketClientStripsDummyURL(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "podman.sock")
	c := newSocketClientFor(missing)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://d/v4.0.0/libpod/_ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Do(req)
	if err == nil {
		t.Fatal("expected dial error for missing socket")
	}
	if strings.Contains(err.Error(), "http://d/") {
		t.Fatalf("error still contains dummy URL prefix: %v", err)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Fatalf("error lost socket path %q: %v", missing, err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist to remain unwrappable, got: %v", err)
	}
}

func TestCleanSocketErrKeepsRealURLs(t *testing.T) {
	orig := &url.Error{Op: "Get", URL: "https://example.com/v1", Err: errors.New("boom")}
	if got := cleanSocketErr(orig); got != orig {
		t.Fatalf("real URL error was altered: got %v, want %v", got, orig)
	}
}

func TestUnmanagedContainersSkipsMissingSocket(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "podman.sock")
	b := &Backend{
		http: newSocketClientFor(missing),
		sock: missing,
	}
	list, err := b.UnmanagedContainers(context.Background(), func(string, string) bool { return false })
	if err != nil {
		t.Fatalf("expected nil error when podman.sock is absent, got: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("expected empty list, got %d items", len(list))
	}
}

func TestSocketClientHonorsLongerContextDeadline(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "p.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`ok`))
	})}
	go srv.Serve(ln)
	defer srv.Close()

	c := newSocketClientFor(sock)
	c.Client.Timeout = 20 * time.Millisecond // shorter than the 80ms response

	// Without a context deadline, Client.Timeout triggers.
	reqShort, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://d/v4.0.0/libpod/_ping", nil)
	if _, err := c.Do(reqShort); err == nil {
		t.Fatal("expected Client.Timeout when request context has no deadline")
	}

	// A long workflow context deadline (e.g. 10m) without withLongSocketTimeout
	// must still enforce Client.Timeout on fast socket queries.
	ctxWorkflow, cancelWorkflow := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancelWorkflow()
	reqWorkflow, _ := http.NewRequestWithContext(ctxWorkflow, http.MethodGet, "http://d/v4.0.0/libpod/_ping", nil)
	if _, err := c.Do(reqWorkflow); err == nil {
		t.Fatal("expected Client.Timeout for unmarked 10m workflow context")
	}

	// With withLongSocketTimeout, the caller's deadline governs instead.
	ctxLong, cancel := context.WithTimeout(withLongSocketTimeout(context.Background()), 2*time.Second)
	defer cancel()
	reqLong, _ := http.NewRequestWithContext(ctxLong, http.MethodGet, "http://d/v4.0.0/libpod/_ping", nil)
	resp, err := c.Do(reqLong)
	if err != nil {
		t.Fatalf("expected marked longer context deadline to succeed, got: %v", err)
	}
	resp.Body.Close()
}
