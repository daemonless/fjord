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
	if len(rows) != 4 {
		t.Fatalf("rows len = %d, want 4", len(rows))
	}
	if rows[0].Total != 1 || rows[0].RawReclaimable != 100000000 {
		t.Fatalf("images row = %+v, want Total=1 RawReclaimable=100000000", rows[0])
	}
	if !strings.Contains(rows[0].Note, "0B dangling") || !strings.Contains(rows[0].Note, "unused tagged images") {
		t.Fatalf("images note = %q, want tagged-unused explanation", rows[0].Note)
	}
	if len(rows[0].Items) != 1 || !strings.Contains(rows[0].Items[0], "ghcr.io/example/base:1") {
		t.Fatalf("images items = %v, want ghcr.io/example/base:1", rows[0].Items)
	}
	if rows[1].Total != 2 || rows[1].RawReclaimable != 1 || rows[1].Reclaimable != "1 stopped" {
		t.Fatalf("containers row = %+v, want Total=2 Reclaimable=1 stopped", rows[1])
	}
	if len(rows[1].Items) != 1 || rows[1].Items[0] != "oldjob" {
		t.Fatalf("containers items = %v, want [oldjob]", rows[1].Items)
	}
	if rows[3].Type != "Build containers" || rows[3].RawReclaimable != 0 {
		t.Fatalf("build row = %+v, want Build containers with 0 reclaimable", rows[3])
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
	writeFake("appjail", `#!/bin/sh
if [ "$1" = "jail" ] && [ "$2" = "list" ]; then
  printf 'myjail\t1\n'
  exit 0
fi
if [ "$1" = "oci" ] && [ "$2" = "get-container-name" ] && [ "$3" = "myjail" ]; then
  printf 'appjail-myjail\n'
  exit 0
fi
exit 0
`)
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

func TestPruneBuildNeverRunsSystemPruneAndProtectsCustomAppJail(t *testing.T) {
	// 1. Without buildah in PATH, Build prune must never run `podman system prune`.
	binNoBuildah := t.TempDir()
	logNoBuildah := filepath.Join(binNoBuildah, "calls.log")
	if err := os.WriteFile(filepath.Join(binNoBuildah, "podman"), []byte("#!/bin/sh\nprintf 'podman %s\\n' \"$*\" >> '"+logNoBuildah+"'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binNoBuildah)
	t.Setenv("FJORD_PODMAN_SOCKET", filepath.Join(binNoBuildah, "missing.sock"))
	b := &Backend{
		sock: filepath.Join(binNoBuildah, "missing.sock"),
		http: pruneDoerFunc(func(r *http.Request) (*http.Response, error) {
			return pruneJSONResp(`[]`), nil
		}),
	}
	rep, err := b.Prune(context.Background(), engine.PruneOptions{Build: true})
	if err != nil {
		t.Fatalf("Prune without buildah: %v", err)
	}
	if !strings.Contains(rep.Output, "buildah is not installed") {
		t.Fatalf("expected clear message when buildah absent, got %q", rep.Output)
	}
	if raw, _ := os.ReadFile(logNoBuildah); strings.Contains(string(raw), "system prune") {
		t.Fatalf("must never invoke podman system prune:\n%s", string(raw))
	}

	// 2. With buildah + appjail, custom-named AppJail OCI containers and non-working
	// storage containers stay; only idle *-working-container entries are removed.
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "calls.log")
	writeFake := func(name, script string) {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFake("buildah", "#!/bin/sh\nprintf 'buildah %s\\n' \"$*\" >> '"+logFile+"'\nexit 0\n")
	writeFake("appjail", `#!/bin/sh
if [ "$1" = "jail" ] && [ "$2" = "list" ]; then
  printf 'customjail\t1\n'
  exit 0
fi
if [ "$1" = "oci" ] && [ "$2" = "get-container-name" ] && [ "$3" = "customjail" ]; then
  printf 'my-custom-oci-working-container\n'
  exit 0
fi
exit 0
`)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	b2 := &Backend{
		sock: filepath.Join(binDir, "missing.sock"),
		http: pruneDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v4.0.0/libpod/containers/json":
				return pruneJSONResp(`[
					{"Id":"cid-custom","Names":["my-custom-oci-working-container"],"State":"storage"},
					{"Id":"cid-other","Names":["manual-storage"],"State":"storage"},
					{"Id":"cid-work","Names":["scratch-working-container"],"State":"storage"}
				]`), nil
			default:
				return pruneJSONResp(`[]`), nil
			}
		}),
	}
	if _, err := b2.Prune(context.Background(), engine.PruneOptions{Build: true}); err != nil {
		t.Fatalf("Prune with custom appjail container: %v", err)
	}
	raw, _ := os.ReadFile(logFile)
	calls := string(raw)
	if strings.Contains(calls, "cid-custom") || strings.Contains(calls, "cid-other") {
		t.Fatalf("must preserve custom AppJail container and non-working storage container:\n%s", calls)
	}
	if !strings.Contains(calls, "buildah rm cid-work") {
		t.Fatalf("expected buildah rm cid-work:\n%s", calls)
	}
}

func TestPruneNetworksPreservesLANAndStoppedStacks(t *testing.T) {
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "calls.log")
	if err := os.WriteFile(filepath.Join(binDir, "podman"), []byte("#!/bin/sh\nprintf 'podman %s\\n' \"$*\" >> '"+logFile+"'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("FJORD_PODMAN_SOCKET", filepath.Join(binDir, "missing.sock"))

	b := &Backend{
		sock: filepath.Join(binDir, "missing.sock"),
		http: pruneDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v4.0.0/libpod/networks/json":
				return pruneJSONResp(`[
					{"name":"podman","driver":"bridge"},
					{"name":"lan","driver":"macvlan"},
					{"name":"userbridge","driver":"bridge"},
					{"name":"stoppedapp_default","driver":"bridge","labels":{"io.podman.compose.project":"stoppedapp"}},
					{"name":"running_default","driver":"bridge","labels":{"io.podman.compose.project":"running"}},
					{"name":"deletedapp_default","driver":"bridge","labels":{"io.podman.compose.project":"deletedapp"}}
				]`), nil
			case "/v4.0.0/libpod/containers/json":
				return pruneJSONResp(`[
					{"Id":"c1","Names":["run1"],"State":"running","Networks":["running_default"]}
				]`), nil
			default:
				return pruneJSONResp(`[]`), nil
			}
		}),
	}
	if _, err := b.Prune(context.Background(), engine.PruneOptions{
		Networks:     true,
		KeepNetworks: []string{"stoppedapp_default"},
		KeepProjects: []string{"stoppedapp"},
	}); err != nil {
		t.Fatalf("Prune networks: %v", err)
	}
	raw, _ := os.ReadFile(logFile)
	calls := string(raw)
	if strings.Contains(calls, "network prune") {
		t.Fatalf("must never invoke unfiltered podman network prune:\n%s", calls)
	}
	for _, keep := range []string{"podman", "lan", "userbridge", "stoppedapp_default", "running_default"} {
		if strings.Contains(calls, "network rm "+keep) {
			t.Fatalf("must not remove %s:\n%s", keep, calls)
		}
	}
	if !strings.Contains(calls, "network rm deletedapp_default") {
		t.Fatalf("expected orphaned compose network deletedapp_default to be removed:\n%s", calls)
	}
}

func TestDiskUsageDoesNotCachePartialFailures(t *testing.T) {
	failCtrs := true
	imgCalls := 0
	b := &Backend{
		http: pruneDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v4.0.0/libpod/images/json":
				imgCalls++
				return pruneJSONResp(`[{"Id":"img1","Size":1000,"Containers":0,"Names":[]}]`), nil
			case "/v4.0.0/libpod/containers/json":
				if failCtrs {
					return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("err"))}, nil
				}
				return pruneJSONResp(`[{"Id":"c1","Names":["web"],"State":"running"}]`), nil
			case "/v4.0.0/libpod/volumes/json":
				if strings.Contains(r.URL.RawQuery, "dangling") {
					return pruneJSONResp(`[{"Name":"v1"}]`), nil
				}
				if failCtrs {
					return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("err"))}, nil
				}
				return pruneJSONResp(`[{"Name":"v1"}]`), nil
			default:
				return pruneJSONResp(`[]`), nil
			}
		}),
	}
	// Put a failing fake podman in PATH so CLI fallback fails when socket returns 500.
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "podman"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	rows1, err := b.DiskUsage(context.Background())
	if err != nil {
		t.Fatalf("first DiskUsage: %v", err)
	}
	if rows1[2].Active < 0 {
		t.Fatalf("expected volume Active clamped >= 0, got %d", rows1[2].Active)
	}
	failCtrs = false
	rows2, err := b.DiskUsage(context.Background())
	if err != nil {
		t.Fatalf("second DiskUsage: %v", err)
	}
	if imgCalls != 2 {
		t.Fatalf("partial failure must not be cached: expected 2 image queries, got %d", imgCalls)
	}
	if rows2[1].Total != 1 || rows2[1].Active != 1 {
		t.Fatalf("expected recovered container counts 1/1, got %+v", rows2[1])
	}
}

func TestDiskUsageInspectsUnusedVolumes(t *testing.T) {
	emptyDir := t.TempDir()
	pgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(pgDir, "PG_VERSION"), []byte("16\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pgDir, "base"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pgDir, "base", "data.bin"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	namedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(namedDir, "config.yml"), []byte("k: v\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	emptyID := strings.Repeat("a", 64)
	pgID := strings.Repeat("b", 64)
	danglingJSON := `[` +
		`{"Name":"` + emptyID + `","Anonymous":true,"Mountpoint":"` + emptyDir + `","CreatedAt":"2026-12-01T10:00:00Z"},` +
		`{"Name":"` + pgID + `","Mountpoint":"` + pgDir + `","CreatedAt":"2026-12-10T10:00:00Z"},` +
		`{"Name":"immich_pgdata","Mountpoint":"` + namedDir + `","CreatedAt":"2026-12-15T10:00:00Z","Labels":{"com.docker.compose.project":"immich"}}` +
		`]`
	b := &Backend{
		http: pruneDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v4.0.0/libpod/images/json", "/v4.0.0/libpod/containers/json":
				return pruneJSONResp(`[]`), nil
			case "/v4.0.0/libpod/volumes/json":
				if strings.Contains(r.URL.RawQuery, "dangling") {
					return pruneJSONResp(danglingJSON), nil
				}
				return pruneJSONResp(danglingJSON), nil
			default:
				return pruneJSONResp(`[]`), nil
			}
		}),
	}

	rows, err := b.DiskUsage(context.Background())
	if err != nil {
		t.Fatalf("DiskUsage: %v", err)
	}
	volRow := rows[2]
	if len(volRow.Volumes) != 3 {
		t.Fatalf("volRow.Volumes len = %d, want 3", len(volRow.Volumes))
	}
	// Risky/non-empty volumes sort ahead of empty anonymous volumes, ordered by size descending.
	if volRow.Volumes[0].Name != pgID || !volRow.Volumes[0].Anonymous || volRow.Volumes[0].Empty {
		t.Fatalf("first volume = %+v, want non-empty anonymous pgID", volRow.Volumes[0])
	}
	if volRow.Volumes[0].SizeBytes != 4099 || len(volRow.Volumes[0].Entries) != 2 || volRow.Volumes[0].Entries[0] != "PG_VERSION" || volRow.Volumes[0].Entries[1] != "base/" {
		t.Fatalf("first volume details = %+v", volRow.Volumes[0])
	}
	if volRow.Volumes[1].Name != "immich_pgdata" || volRow.Volumes[1].Anonymous || volRow.Volumes[1].Project != "immich" {
		t.Fatalf("second volume = %+v, want named immich_pgdata from immich", volRow.Volumes[1])
	}
	if volRow.Volumes[2].Name != emptyID || !volRow.Volumes[2].Anonymous || !volRow.Volumes[2].Empty || volRow.Volumes[2].SizeBytes != 0 {
		t.Fatalf("third volume = %+v, want empty anonymous emptyID", volRow.Volumes[2])
	}
	if !strings.Contains(volRow.Reclaimable, "3 unused (") {
		t.Fatalf("volRow.Reclaimable = %q, want size summary", volRow.Reclaimable)
	}

	// All-empty anonymous volumes report "(all empty)" in Reclaimable.
	bEmpty := &Backend{
		http: pruneDoerFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v4.0.0/libpod/volumes/json":
				return pruneJSONResp(`[{"Name":"` + emptyID + `","Mountpoint":"` + emptyDir + `"}]`), nil
			default:
				return pruneJSONResp(`[]`), nil
			}
		}),
	}
	emptyRows, err := bEmpty.DiskUsage(context.Background())
	if err != nil {
		t.Fatalf("all-empty DiskUsage: %v", err)
	}
	if emptyRows[2].Reclaimable != "1 unused (all empty)" {
		t.Fatalf("all-empty Reclaimable = %q, want %q", emptyRows[2].Reclaimable, "1 unused (all empty)")
	}

	// Expired volume inspection context skips mountpoint walk conservatively.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	uninspected, ok := inspectUnusedVolume(canceledCtx, diskVolumeEntry{
		Name:       emptyID,
		Mountpoint: emptyDir,
	})
	if ok || uninspected.Empty || !uninspected.Anonymous {
		t.Fatalf("canceled inspectUnusedVolume = (%+v, %v), want inspected=false Empty=false Anonymous=true", uninspected, ok)
	}
}
