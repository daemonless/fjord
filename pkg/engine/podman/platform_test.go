package podman

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/stack"
)

func TestExpectedPlatform(t *testing.T) {
	if got := expectedPlatform("freebsd", "amd64", ""); got != "freebsd/amd64" {
		t.Errorf("freebsd empty declared = %q, want freebsd/amd64", got)
	}
	if got := expectedPlatform("freebsd", "amd64", "linux/amd64"); got != "linux/amd64" {
		t.Errorf("freebsd linux/amd64 = %q, want linux/amd64", got)
	}
	if got := expectedPlatform("freebsd", "arm64", "linux/arm64"); got != "linux/arm64" {
		t.Errorf("freebsd arm64 linux/arm64 = %q, want linux/arm64", got)
	}
	if got := expectedPlatform("freebsd", "amd64", "linux/arm64"); got != "freebsd/amd64" {
		t.Errorf("freebsd foreign arch = %q, want freebsd/amd64", got)
	}
	if got := expectedPlatform("linux", "amd64", "freebsd/amd64"); got != "linux/amd64" {
		t.Errorf("linux foreign os = %q, want linux/amd64", got)
	}
}

func TestWrongPlatform(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v4.0.0/libpod/images/match/json":
			io.WriteString(w, `{"Os":"`+runtime.GOOS+`","Architecture":"`+runtime.GOARCH+`"}`)
		case r.URL.Path == "/v4.0.0/libpod/images/foreign/json":
			io.WriteString(w, `{"Os":"linux","Architecture":"s390x"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	b := &Backend{http: &http.Client{Timeout: time.Second, Transport: &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) { return u, nil },
	}}}
	st := &stack.Stack{
		Compose: "services:\n  ok:\n    image: match\n  bad:\n    image: foreign\n",
	}
	if got := b.wrongPlatform(context.Background(), st, []string{"ok"}); len(got) != 0 {
		t.Errorf("matching host platform returned errors: %v", got)
	}
	if got := b.wrongPlatform(context.Background(), st, []string{"bad"}); len(got) != 1 {
		t.Errorf("foreign arch returned %v, want 1 error", got)
	}
}
