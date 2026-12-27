package podman

import (
	"bytes"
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

func TestNormalizeAndExpectedPlatformBareOS(t *testing.T) {
	if got := expectedPlatform("freebsd", "amd64", "linux"); got != "linux/amd64" {
		t.Errorf("freebsd/amd64 bare linux = %q, want linux/amd64", got)
	}
	if got := expectedPlatform("freebsd", "arm64", "linux"); got != "linux/arm64" {
		t.Errorf("freebsd/arm64 bare linux = %q, want linux/arm64", got)
	}
	if got := expectedPlatform("freebsd", "amd64", "freebsd"); got != "freebsd/amd64" {
		t.Errorf("freebsd/amd64 bare freebsd = %q, want freebsd/amd64", got)
	}
	if got := expectedPlatform("linux", "amd64", " Linux "); got != "linux/amd64" {
		t.Errorf("linux/amd64 trimmed Linux = %q, want linux/amd64", got)
	}
	if got := expectedPlatform("linux", "amd64", "freebsd"); got != "linux/amd64" {
		t.Errorf("linux/amd64 bare freebsd = %q, want linux/amd64", got)
	}
}

func TestPullMissingNormalizesBarePlatform(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v4.0.0/libpod/images/present-linux/json":
			io.WriteString(w, `{"Os":"linux","Architecture":"`+runtime.GOARCH+`"}`)
		case "/v4.0.0/libpod/images/present-freebsd/json":
			io.WriteString(w, `{"Os":"freebsd","Architecture":"`+runtime.GOARCH+`"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	b := &Backend{http: &http.Client{Timeout: time.Second, Transport: &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) { return u, nil },
	}}}

	// Already-pulled image matching bare platform: linux or platform: freebsd is not re-pulled.
	stPresent := &stack.Stack{
		Compose: `services:
  lx:
    image: present-linux
    platform: linux
  fb:
    image: present-freebsd
    platform: freebsd
`,
	}
	missing, imgs := b.missingPullTargets(context.Background(), stPresent, nil)
	if len(missing) != 0 || len(imgs) != 0 {
		t.Fatalf("expected no missing targets for bare platforms matching local images, got %+v", missing)
	}
	// pullMissing returns nil without executing podman even with empty PATH.
	t.Setenv("PATH", t.TempDir())
	var out bytes.Buffer
	if err := b.pullMissing(context.Background(), &out, stPresent, nil); err != nil {
		t.Fatalf("pullMissing returned error for already-present bare platform images: %v", err)
	}

	// Missing image with bare platform: linux normalizes pull target to linux/<goarch>.
	stAbsent := &stack.Stack{
		Compose: `services:
  lx:
    image: absent-linux
    platform: linux
`,
	}
	missing, _ = b.missingPullTargets(context.Background(), stAbsent, nil)
	want := "linux/" + runtime.GOARCH
	if len(missing) != 1 || missing[0].image != "absent-linux" || missing[0].platform != want {
		t.Fatalf("missingPullTargets = %+v, want [{image:absent-linux platform:%s}]", missing, want)
	}
}
