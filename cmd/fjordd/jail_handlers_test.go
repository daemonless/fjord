package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

type fakePersistentBackend struct {
	planTestBackend
	createFn    func(ctx context.Context, spec engine.PersistentJailSpec, out io.Writer) error
	destroyHits int
	rootStorage *engine.JailStorage
}

func (f *fakePersistentBackend) Releases(context.Context) ([]engine.JailRelease, error) {
	return nil, nil
}

func (f *fakePersistentBackend) CreateJail(ctx context.Context, spec engine.PersistentJailSpec, out io.Writer) error {
	if f.createFn != nil {
		return f.createFn(ctx, spec, out)
	}
	return nil
}

func (f *fakePersistentBackend) DestroyJail(context.Context, string, io.Writer) error {
	f.destroyHits++
	return nil
}

func (f *fakePersistentBackend) ListPackages(context.Context, string) ([]engine.JailPackage, error) {
	return nil, nil
}

func (f *fakePersistentBackend) InstallPackages(context.Context, string, []string, io.Writer) error {
	return nil
}

func (f *fakePersistentBackend) RemovePackage(context.Context, string, string, io.Writer) error {
	return nil
}

func (f *fakePersistentBackend) ListServices(context.Context, string) ([]engine.JailService, error) {
	return nil, nil
}

func (f *fakePersistentBackend) ControlService(context.Context, string, string, string, io.Writer) error {
	return nil
}

func (f *fakePersistentBackend) SetServiceEnabled(context.Context, string, string, bool) error {
	return nil
}

func (f *fakePersistentBackend) ApplyJailConfig(context.Context, *stack.Stack, io.Writer) error {
	return nil
}

func (f *fakePersistentBackend) JailStorage(context.Context, string) (*engine.JailStorage, error) {
	return f.rootStorage, nil
}

func newTestJailServer(t *testing.T, be *fakePersistentBackend) *server {
	t.Helper()
	root := filepath.Join(t.TempDir(), "fjord")
	stacksDir := filepath.Join(root, "stacks")
	mgr := stack.NewManager(stacksDir)
	srv := &server{
		manager:   mgr,
		backends:  map[string]engine.Backend{"podman": be},
		defEngine: "podman",
		fjordRoot: root,
		stacksDir: stacksDir,
		hist:      history.New(root),
		events:    newEventHub(),
		live:      newLiveStatus(),
		health:    newHealthMonitor(),
	}
	return srv
}

func TestHandleJailCreateSecurityValidationAndComposeTruth(t *testing.T) {
	var gotSpec engine.PersistentJailSpec
	be := &fakePersistentBackend{
		planTestBackend: planTestBackend{caps: engine.Capabilities{LinuxCompat: true, PersistentJails: true}},
		createFn: func(_ context.Context, spec engine.PersistentJailSpec, out io.Writer) error {
			gotSpec = spec
			_, _ = io.WriteString(out, "[fjord] created\n")
			return nil
		},
	}
	srv := newTestJailServer(t, be)
	srv.hostOSOverride = "freebsd"
	srv.platformsFn = func(_ context.Context, _, _ string) ([]string, error) {
		return nil, errors.New("offline")
	}

	cases := []struct {
		name string
		body string
		code int
	}{
		{"reserved reorder", `{"name":"reorder","release":"alpine:3.21"}`, http.StatusBadRequest},
		{"overlong jail name", `{"name":"` + strings.Repeat("a", 80) + `","release":"alpine:3.21"}`, http.StatusBadRequest},
		{"local dir transport", `{"name":"dev","release":"dir:/var/db/fjord"}`, http.StatusBadRequest},
		{"oci-archive transport", `{"name":"dev","release":"oci-archive:/etc/passwd"}`, http.StatusBadRequest},
		{"ipv6 zone id", `{"name":"dev","release":"alpine:3.21","ip":"fe80::1%epair0b"}`, http.StatusBadRequest},
		{"fjordRoot mount", `{"name":"dev","release":"alpine:3.21","mounts":["` + srv.fjordRoot + `:/mnt"]}`, http.StatusBadRequest},
		{"colon U mount option", `{"name":"dev","release":"alpine:3.21","mounts":["/mnt/data:/data:U"]}`, http.StatusBadRequest},
		{"trailing colon mount", `{"name":"dev","release":"alpine:3.21","mounts":["/mnt/data:/data:"]}`, http.StatusBadRequest},
		{"trailing comma mount opt", `{"name":"dev","release":"alpine:3.21","mounts":["/mnt/data:/data:ro,"]}`, http.StatusBadRequest},
		{"leading comma mount opt", `{"name":"dev","release":"alpine:3.21","mounts":["/mnt/data:/data:,ro"]}`, http.StatusBadRequest},
		{"selinux z mount on freebsd", `{"name":"dev","release":"alpine:3.21","mounts":["/mnt/data:/data:z"]}`, http.StatusBadRequest},
		{"selinux Z mount on freebsd", `{"name":"dev","release":"alpine:3.21","mounts":["/mnt/data:/data:Z"]}`, http.StatusBadRequest},
		{"duplicate cleaned mount dest", `{"name":"dev","release":"alpine:3.21","mounts":["/mnt/a:/data","/mnt/b:/data/"]}`, http.StatusBadRequest},
		{"apt remove pkg suffix", `{"name":"dev","release":"alpine:3.21","packages":["bash-"]}`, http.StatusBadRequest},
		{"freebsd release on non-native engine", `{"name":"dev","release":"15.2-RELEASE"}`, http.StatusBadRequest},
		{"linux disabled", `{"name":"dev","release":"ubuntu:24.04","platform":"linux"}`, http.StatusConflict},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/api/jails/create", strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		srv.handleJailCreate(rec, req)
		if rec.Code != tc.code {
			t.Fatalf("%s: status = %d, want %d (body=%q)", tc.name, rec.Code, tc.code, rec.Body.String())
		}
	}

	// Custom Linux-only OCI image on FreeBSD with AllowLinuxContainers=true auto-detects linux/<arch>.
	srv.allowLinux.Store(true)
	srv.platformsFn = func(_ context.Context, _, _ string) ([]string, error) {
		return []string{"linux/" + runtime.GOARCH}, nil
	}
	mntSrc := filepath.Join(t.TempDir(), "shared")
	if err := os.MkdirAll(mntSrc, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", mntSrc, err)
	}
	validBody := `{"name":"devbox","release":"docker.io/library/ubuntu:24.04","keepAlive":true,"webPort":8080,"allow":["allow.mlock"],"mounts":["` + mntSrc + `:/data:ro"],"packages":["tmux"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/jails/create", strings.NewReader(validBody))
	rec := httptest.NewRecorder()
	srv.handleJailCreate(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid create status = %d: %s", rec.Code, rec.Body.String())
	}
	wantPlat := "linux/" + runtime.GOARCH
	if gotSpec.Platform != wantPlat {
		t.Fatalf("auto-detected platform = %q, want %s", gotSpec.Platform, wantPlat)
	}
	if len(gotSpec.Mounts) != 1 || gotSpec.Mounts[0] != mntSrc+":/data:ro" {
		t.Fatalf("mounts = %+v", gotSpec.Mounts)
	}
	st, err := srv.manager.Get("devbox")
	if err != nil {
		t.Fatal(err)
	}
	if st.State == nil || !st.State.PersistentJail || st.State.UpdatePolicy != "off" {
		t.Fatalf("unexpected state: %+v", st.State)
	}
	for _, want := range []string{"web_port: 8080", "org.freebsd.jail.allow.mlock: \"true\"", `platform: "` + wantPlat + `"`, `:/data:ro"`} {
		if !strings.Contains(st.Compose, want) {
			t.Fatalf("compose missing %q:\n%s", want, st.Compose)
		}
	}
}

func TestHandleJailCreatePreExistingHostContainerNeverDestroyed(t *testing.T) {
	be := &fakePersistentBackend{
		planTestBackend: planTestBackend{caps: engine.Capabilities{PersistentJails: true}},
		createFn: func(_ context.Context, _ engine.PersistentJailSpec, _ io.Writer) error {
			return errors.New(`a podman container named "unmanaged" already exists on this host`)
		},
	}
	srv := newTestJailServer(t, be)
	srv.hostOSOverride = "linux"

	req := httptest.NewRequest(http.MethodPost, "/api/jails/create", strings.NewReader(`{"name":"unmanaged","release":"alpine:3.21"}`))
	rec := httptest.NewRecorder()
	srv.handleJailCreate(rec, req)
	if be.destroyHits != 0 {
		t.Fatalf("DestroyJail called %d times on pre-existing unmanaged container, want 0", be.destroyHits)
	}
	if !strings.Contains(rec.Body.String(), "[error]") {
		t.Fatalf("expected [error] in stream output, got %q", rec.Body.String())
	}
}

func TestSwallowClosedPipeDoesNotAbortWriter(t *testing.T) {
	pr, pw := io.Pipe()
	_ = pr.Close()
	var kept bytes.Buffer
	mw := io.MultiWriter(swallowClosedPipe{pw: pw}, &kept)
	n, err := mw.Write([]byte("hello after browser tab closed\n"))
	if err != nil || n == 0 || kept.String() != "hello after browser tab closed\n" {
		t.Fatalf("Write after reader close failed: n=%d err=%v kept=%q", n, err, kept.String())
	}
}

func TestResolveStackDatasetsDualRootAndAppData(t *testing.T) {
	be := &fakePersistentBackend{
		planTestBackend: planTestBackend{caps: engine.Capabilities{PersistentJails: true}},
		rootStorage:     &engine.JailStorage{Driver: "zfs", Dataset: "zroot/var/db/containers/layer123"},
	}
	srv := newTestJailServer(t, be)
	st := &stack.Stack{
		Name: "devbox",
		State: &stack.State{
			Engine:         "podman",
			PersistentJail: true,
			Dataset:        "zroot/containers/devbox",
		},
	}
	primary, companion, isRoot := srv.resolveStackDatasets(context.Background(), st)
	if primary != "zroot/var/db/containers/layer123" || companion != "zroot/containers/devbox" || !isRoot {
		t.Fatalf("got primary=%q companion=%q isRoot=%v", primary, companion, isRoot)
	}
}

func TestHandleJailBaseTagsRejectsUncatalogedRepo(t *testing.T) {
	be := &fakePersistentBackend{
		planTestBackend: planTestBackend{caps: engine.Capabilities{PersistentJails: true}},
	}
	srv := newTestJailServer(t, be)
	req := httptest.NewRequest(http.MethodGet, "/api/jails/tags?image=169.254.169.254/internal/repo", nil)
	rec := httptest.NewRecorder()
	srv.handleJailBaseTags(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d (body=%q)", rec.Code, http.StatusNotFound, rec.Body.String())
	}
}

func TestHandleStackRoutesRejectsReservedFlagAndOverlongNames(t *testing.T) {
	be := &fakePersistentBackend{
		planTestBackend: planTestBackend{caps: engine.Capabilities{PersistentJails: true}},
	}
	srv := newTestJailServer(t, be)
	mux := http.NewServeMux()
	srv.routes(mux)

	body := `{"compose":"services:\n  app:\n    image: alpine:3.21\n"}`
	for _, name := range []string{"reorder", "REORDER", "-leadingdash", "_leadingunderscore", strings.Repeat("a", 80)} {
		req := httptest.NewRequest(http.MethodPost, "/api/stacks/"+name+"/save", strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST /api/stacks/%s/save status = %d, want 400 (body=%q)", name, rec.Code, rec.Body.String())
		}
	}
}

func TestHandleJailCreateStartFlag(t *testing.T) {
	var specs []engine.PersistentJailSpec
	be := &fakePersistentBackend{
		planTestBackend: planTestBackend{caps: engine.Capabilities{PersistentJails: true}},
		createFn: func(_ context.Context, spec engine.PersistentJailSpec, out io.Writer) error {
			specs = append(specs, spec)
			_, _ = io.WriteString(out, "[fjord] created\n")
			return nil
		},
	}
	srv := newTestJailServer(t, be)
	srv.hostOSOverride = "freebsd"
	srv.platformsFn = func(_ context.Context, _, _ string) ([]string, error) {
		return nil, errors.New("offline")
	}

	req1 := httptest.NewRequest(http.MethodPost, "/api/jails/create", strings.NewReader(`{"name":"runbox","release":"ghcr.io/daemonless/base:15"}`))
	rec1 := httptest.NewRecorder()
	srv.handleJailCreate(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("default create status = %d, want 200: %s", rec1.Code, rec1.Body.String())
	}
	st1, err := srv.manager.Get("runbox")
	if err != nil {
		t.Fatalf("get runbox: %v", err)
	}
	if st1.State == nil || st1.State.DesiredState != "running" {
		t.Fatalf("runbox DesiredState = %+v, want running", st1.State)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/jails/create", strings.NewReader(`{"name":"stopbox","release":"ghcr.io/daemonless/base:15","start":false}`))
	rec2 := httptest.NewRecorder()
	srv.handleJailCreate(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("stopped create status = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
	st2, err := srv.manager.Get("stopbox")
	if err != nil {
		t.Fatalf("get stopbox: %v", err)
	}
	if st2.State == nil || st2.State.DesiredState != "stopped" {
		t.Fatalf("stopbox DesiredState = %+v, want stopped", st2.State)
	}
	if len(specs) != 2 || specs[0].NoStart || !specs[1].NoStart {
		t.Fatalf("specs NoStart = %+v, want [false, true]", specs)
	}
}
