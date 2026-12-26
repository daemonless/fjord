package podman

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
)

type stubDoer func(*http.Request) (*http.Response, error)

func (f stubDoer) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestJailStorageOverlayUpperDir(t *testing.T) {
	upper := t.TempDir()
	buf := make([]byte, 8192)
	_, _ = rand.Read(buf)
	if err := os.WriteFile(filepath.Join(upper, "upgraded.deb"), buf, 0o644); err != nil {
		t.Fatal(err)
	}
	b := &Backend{
		http: stubDoer(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v4.0.0/libpod/containers/devbox/json" {
				t.Fatalf("unexpected path %s", r.URL.Path)
			}
			body := `{"GraphDriver":{"Name":"overlay","Data":{"UpperDir":` + `"` + upper + `"` + `}}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(body)),
			}, nil
		}),
	}
	st, err := b.JailStorage(context.Background(), "devbox")
	if err != nil {
		t.Fatal(err)
	}
	if st == nil || st.Driver != "overlay" || st.Path != upper || st.WritableBytes < 8192 || st.WritableBytes > 16384 {
		t.Fatalf("unexpected JailStorage: %+v", st)
	}
}

func TestResolvePodmanGraphStorageZFS(t *testing.T) {
	gd := podmanGraphDriver{
		Name: "zfs",
		Data: map[string]string{
			"Dataset":    "zroot/containers-storage/8847cd2a",
			"Mountpoint": "/var/db/containers/storage/zfs/graph/8847cd2a",
		},
	}
	st := resolvePodmanGraphStorage(context.Background(), gd, func(_ context.Context, target string) (string, int64, int64, string, bool) {
		if target != "zroot/containers-storage/8847cd2a" {
			t.Fatalf("unexpected target %q", target)
		}
		return target, 172032, 75296768, "legacy", true
	})
	if st == nil || st.Driver != "zfs" || st.Dataset != "zroot/containers-storage/8847cd2a" ||
		st.Path != "/var/db/containers/storage/zfs/graph/8847cd2a" ||
		st.WritableBytes != 172032 || st.TotalBytes != 75296768 {
		t.Fatalf("unexpected ZFS JailStorage: %+v", st)
	}
}

func TestValidatePodmanVolumeSpecForOSSELinuxAndEmptyOption(t *testing.T) {
	vol := compose.VolMount{Source: "/mnt/data", Dest: "/data", Options: []string{"z"}}
	if _, _, _, err := validatePodmanVolumeSpecForOS(vol, "/var/db/fjord", "freebsd"); !errors.Is(err, engine.ErrInvalidInput) || !strings.Contains(err.Error(), "SELinux") {
		t.Fatalf("freebsd :z got %v, want ErrInvalidInput mentioning SELinux", err)
	}
	spec, dst, _, err := validatePodmanVolumeSpecForOS(vol, "/var/db/fjord", "linux")
	if err != nil || spec != "/mnt/data:/data:z" || dst != "/data" {
		t.Fatalf("linux :z got (%q, %q, %v)", spec, dst, err)
	}
	emptyOpt := compose.VolMount{Source: "/mnt/data", Dest: "/data", Options: []string{"ro", ""}}
	if _, _, _, err := validatePodmanVolumeSpecForOS(emptyOpt, "/var/db/fjord", "linux"); !errors.Is(err, engine.ErrInvalidInput) {
		t.Fatalf("empty option got %v, want ErrInvalidInput", err)
	}
}
