package podman

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
