package podman

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/stack"
)

// A partial update force-removes and starts only the services it names. The
// whole-stack list is what a refused recreate used to remove, taking immich's
// database down to update its ML image.
func TestOfServices(t *testing.T) {
	cs := []libpodContainer{
		{Names: []string{"immich_server_1"}, Labels: map[string]string{"io.podman.compose.service": "immich-server"}},
		{Names: []string{"immich_database_1"}, Labels: map[string]string{"io.podman.compose.service": "database"}},
		{Names: []string{"immich_redis_1"}, Labels: map[string]string{"io.podman.compose.service": "redis"}},
	}
	if got := containerNames(ofServices(cs, []string{"database"})); !reflect.DeepEqual(got, []string{"immich_database_1"}) {
		t.Errorf("database only: %v", got)
	}
	if got := containerNames(ofServices(cs, nil)); len(got) != 3 {
		t.Errorf("no filter should be the whole stack, got %v", got)
	}
	if got := ofServices(cs, []string{"nope"}); len(got) != 0 {
		t.Errorf("unknown service matched %v", got)
	}
}

// Measured on saturn with podman-compose 1.5.0: `up --remove-orphans
// --no-deps b` deletes a's container, because a service left off the list
// counts as an orphan. A partial update must never carry the flag.
func TestUpArgsPartialNeverRemovesOrphans(t *testing.T) {
	for _, a := range upArgs(recreateAll, []string{"database"}) {
		if a == "--remove-orphans" {
			t.Fatalf("partial update carries --remove-orphans: %v", upArgs(recreateAll, []string{"database"}))
		}
	}
	got := upArgs(recreateAll, []string{"database"})
	want := []string{"--in-pod=false", "up", "-d", "--force-recreate", "--no-deps", "database"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("partial: %v, want %v", got, want)
	}
	// The whole stack still clears services dropped from the compose.
	if got := upArgs(recreateChanged, nil); !reflect.DeepEqual(got, []string{"--in-pod=false", "up", "-d", "--remove-orphans"}) {
		t.Errorf("whole stack: %v", got)
	}
}

// Read in podman-compose 1.5.0 (compose_up): a plain `up` tears down EVERY
// container when any one's config hash differs from the file's -- which is
// the case for all the others once Apply recreated one. Starting the rest
// after it must not recreate: crafting-apps' 12 other apps were all re-made
// for a change to photocraft.
func TestUpArgsTheRestRecreatesNothing(t *testing.T) {
	got := upArgs(recreateNone, nil)
	want := []string{"--in-pod=false", "up", "-d", "--remove-orphans", "--no-recreate"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the rest: %v, want %v", got, want)
	}
}

func TestBringUpCreatedFallbackVsRecreateFailFast(t *testing.T) {
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "podman.log")
	composeScript := "#!/bin/sh\necho 'Error: container start failed after create' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(binDir, "podman-compose"), []byte(composeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	podmanScript := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
case "$1" in
  ps) echo '[]' ;;
  info) echo 'cni' ;;
esac
exit 0
`, logPath)
	if err := os.WriteFile(filepath.Join(binDir, "podman"), []byte(podmanScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	created := time.Now().UTC().Format(time.RFC3339Nano)
	containersBody := fmt.Sprintf(`[{"Id":"c1","Names":["/sonarr_sonarr_1"],"State":"created","Created":%q,"Labels":{"io.podman.compose.service":"sonarr","io.podman.compose.project":"sonarr"}}]`, created)
	imgBody := fmt.Sprintf(`{"Os":%q,"Architecture":%q}`, runtime.GOOS, runtime.GOARCH)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v4.0.0/libpod/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			io.WriteString(w, imgBody)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			io.WriteString(w, containersBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	b := &Backend{http: &http.Client{Timeout: time.Second, Transport: &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) { return u, nil },
	}}}
	s := &stack.Stack{
		Name:    "sonarr",
		Dir:     t.TempDir(),
		Compose: "services:\n  sonarr:\n    image: ghcr.io/daemonless/sonarr:latest\n",
	}

	runBringUp := func(mode recreate) (string, string) {
		_ = os.WriteFile(logPath, nil, 0o644)
		pr, pw := io.Pipe()
		done := make(chan string)
		go func() {
			out, _ := io.ReadAll(pr)
			done <- string(out)
		}()
		b.bringUp(context.Background(), pw, s, mode, nil)
		pw.Close()
		out := <-done
		calls, _ := os.ReadFile(logPath)
		return out, string(calls)
	}

	// Up (recreateChanged): composeUp exits non-zero after leaving sonarr in
	// "created"; bringUp must fall through to `podman start sonarr_sonarr_1`.
	upOut, upCalls := runBringUp(recreateChanged)
	if strings.Contains(upOut, "[error] recreate failed") {
		t.Fatalf("Up reported recreate failed:\n%s", upOut)
	}
	if !strings.Contains(upCalls, "start sonarr_sonarr_1") {
		t.Fatalf("Up did not fall through to podman start; calls=%q\nout:\n%s", upCalls, upOut)
	}

	// Recreate (recreateAll): composeUp exits non-zero even after force-remove
	// retry; bringUp must fail fast with [error] recreate failed and NOT start.
	recOut, recCalls := runBringUp(recreateAll)
	if !strings.Contains(recOut, "[error] recreate failed") {
		t.Fatalf("Recreate did not report recreate failed:\n%s", recOut)
	}
	if strings.Contains(recCalls, "start ") {
		t.Fatalf("Recreate must not fall through to podman start; calls=%q\nout:\n%s", recCalls, recOut)
	}

	// Corrupted compose.yaml on disk: plain Up must fail closed and NEVER
	// fall through to `podman start` on a stale existing container.
	s.Compose = "services: [:::broken"
	badOut, badCalls := runBringUp(recreateChanged)
	if !strings.Contains(badOut, "[error] invalid compose YAML:") {
		t.Fatalf("Corrupted compose did not fail with YAML error:\n%s", badOut)
	}
	if strings.Contains(badCalls, "start ") || strings.Contains(badCalls, "compose ") {
		t.Fatalf("Corrupted compose must not invoke compose or podman start; calls=%q\nout:\n%s", badCalls, badOut)
	}
}
