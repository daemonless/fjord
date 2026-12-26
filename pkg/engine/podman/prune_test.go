package podman

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
)

type pruneDoerFunc func(*http.Request) (*http.Response, error)

func (f pruneDoerFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func pruneJSONResp(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewBufferString(body)),
		Header:     make(http.Header),
	}
}

func TestDiskUsageDeduplicatesAndExplainsTaggedImagesAndPersistentContainers(t *testing.T) {
	b := &Backend{
		http: pruneDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v4.0.0/libpod/images/json":
				return pruneJSONResp(`[
					{"Id":"img1","Size":100000000,"Containers":0,"Names":["ghcr.io/example/base:1","ghcr.io/example/base:latest"]},
					{"Id":"img1","Size":100000000,"Containers":0,"Names":["ghcr.io/example/base:latest"]}
				]`), nil
			case "/v4.0.0/libpod/containers/json":
				return pruneJSONResp(`[
					{"Id":"c1","Names":["devbox"],"State":"exited","Labels":{"io.daemonless.fjord.persistent":"true"}},
					{"Id":"c2","Names":["oldjob"],"State":"exited","Labels":{}},
					{"Id":"c3","Names":["appjail-web"],"State":"storage"}
				]`), nil
			case "/v4.0.0/libpod/volumes/json":
				return pruneJSONResp(`[]`), nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		}),
	}

	rows, err := b.DiskUsage(context.Background())
	if err != nil {
		t.Fatalf("DiskUsage: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows len = %d, want 3", len(rows))
	}
	if rows[0].Total != 1 || rows[0].RawReclaimable != 100000000 {
		t.Fatalf("images row = %+v, want Total=1 RawReclaimable=100000000", rows[0])
	}
	if !strings.Contains(rows[0].Note, "0B dangling; check All unused images") {
		t.Fatalf("images note = %q, want tagged-unused explanation", rows[0].Note)
	}
	if rows[1].Total != 2 || rows[1].RawReclaimable != 1 || rows[1].Reclaimable != "1 stopped" {
		t.Fatalf("containers row = %+v, want Total=2 Reclaimable=1 stopped", rows[1])
	}
}

func TestPruneBuildSkipsAppJailExternalContainersAndSurfacesErrors(t *testing.T) {
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "calls.log")

	writeFake := func(name, script string) {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFake("buildah", "#!/bin/sh\nprintf 'buildah %s\\n' \"$*\" >> '"+logFile+"'\nexit 0\n")
	writeFake("podman", "#!/bin/sh\nprintf 'podman %s\\n' \"$*\" >> '"+logFile+"'\nexit 0\n")
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("FJORD_PODMAN_SOCKET", filepath.Join(binDir, "nonexistent.sock"))

	imgsJSON := `[{"Id":"d1","Size":50000000,"Containers":0,"Names":[]}]`
	b := &Backend{
		sock: filepath.Join(binDir, "nonexistent.sock"),
		http: pruneDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v4.0.0/libpod/containers/json":
				return pruneJSONResp(`[
					{"Id":"aj111","Names":["appjail-myjail"],"State":"storage"},
					{"Id":"wk222","Names":["foo-working-container"],"State":"storage"}
				]`), nil
			case "/v4.0.0/libpod/images/json":
				cur := imgsJSON
				imgsJSON = `[]`
				return pruneJSONResp(cur), nil
			default:
				return pruneJSONResp(`[]`), nil
			}
		}),
	}

	rep, err := b.Prune(context.Background(), engine.PruneOptions{
		Containers: true,
		Images:     true,
		Build:      true,
	})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if rep.Reclaimed == "" {
		t.Fatalf("expected non-empty Reclaimed from before/after image delta, got %+v", rep)
	}

	raw, _ := os.ReadFile(logFile)
	calls := string(raw)
	if strings.Contains(calls, "aj111") || strings.Contains(calls, "system prune --build") {
		t.Fatalf("must never remove appjail-* or run system prune --build:\n%s", calls)
	}
	if !strings.Contains(calls, "buildah rm wk222") {
		t.Fatalf("expected buildah rm wk222 in calls:\n%s", calls)
	}

	// Verify command failure returns an error instead of silently succeeding.
	writeFake("podman", "#!/bin/sh\necho 'storage layer busy' >&2\nexit 125\n")
	if _, err := b.Prune(context.Background(), engine.PruneOptions{Images: true}); err == nil {
		t.Fatal("expected Prune error when podman exits 125")
	}
}

func TestDiskUsageCachesAndInvalidates(t *testing.T) {
	calls := 0
	b := &Backend{
		http: pruneDoerFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/v4.0.0/libpod/images/json" {
				calls++
				return pruneJSONResp(`[{"Id":"img1","Size":1000,"Containers":0,"Names":[]}]`), nil
			}
			return pruneJSONResp(`[]`), nil
		}),
	}
	rows1, err := b.DiskUsage(context.Background())
	if err != nil {
		t.Fatalf("first DiskUsage: %v", err)
	}
	rows1[0].Total = 999 // mutating returned copy must not corrupt cache
	rows2, err := b.DiskUsage(context.Background())
	if err != nil {
		t.Fatalf("cached DiskUsage: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 backend call with warm cache, got %d", calls)
	}
	if rows2[0].Total != 1 {
		t.Fatalf("cache was mutated: got Total=%d, want 1", rows2[0].Total)
	}
	b.InvalidateDiskUsage()
	if _, err := b.DiskUsage(context.Background()); err != nil {
		t.Fatalf("DiskUsage after invalidate: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 backend calls after invalidate, got %d", calls)
	}
}
