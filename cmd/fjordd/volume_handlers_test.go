package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

type fakeVolumeBackend struct {
	engine.Backend
	removed   []string
	forced    []bool
	createErr error
}

func (f *fakeVolumeBackend) CreateVolume(_ context.Context, spec engine.VolumeSpec) (engine.Volume, error) {
	if f.createErr != nil {
		return engine.Volume{}, f.createErr
	}
	return engine.Volume{Name: spec.Name, Driver: "local", Kind: spec.Kind}, nil
}

func (f *fakeVolumeBackend) RemoveVolume(_ context.Context, name string, force bool) error {
	f.removed = append(f.removed, name)
	f.forced = append(f.forced, force)
	return nil
}

func TestHandleVolumeDeleteRefusesStoppedStackReferenceUnlessForced(t *testing.T) {
	mgr := stack.NewManager(t.TempDir())
	compose, err := composepkg.AttachVolume(
		"services:\n  app:\n    image: example.org/app:latest\n",
		composepkg.FirstService,
		"media",
		"/data",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Save(&stack.Stack{Name: "stopped-app", Compose: compose}); err != nil {
		t.Fatal(err)
	}
	be := &fakeVolumeBackend{}
	srv := &server{
		manager:   mgr,
		backends:  map[string]engine.Backend{"podman": be},
		defEngine: "podman",
	}

	for _, vol := range []string{"media", "stopped-app_media"} {
		rec := httptest.NewRecorder()
		srv.handleVolumeDelete(rec, httptest.NewRequest(http.MethodDelete, "/api/volumes/"+vol, nil))
		if rec.Code != http.StatusConflict {
			t.Fatalf("DELETE %s status = %d, want 409; body = %q", vol, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "stopped-app") || len(be.removed) != 0 {
			t.Fatalf("unexpected conflict response %q or backend calls %v", rec.Body.String(), be.removed)
		}
	}

	// Force=true and force=1 both bypass the compose-level check.
	for _, query := range []string{"?force=true", "?force=1"} {
		rec := httptest.NewRecorder()
		srv.handleVolumeDelete(rec, httptest.NewRequest(http.MethodDelete, "/api/volumes/media"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("DELETE %s status = %d, want 200; body = %q", query, rec.Code, rec.Body.String())
		}
	}
	if len(be.removed) != 2 || !be.forced[0] || !be.forced[1] {
		t.Fatalf("removed = %v forced = %v", be.removed, be.forced)
	}

	// Once the volume is unmounted from the stack, unforced delete succeeds.
	unmounted, err := composepkg.RemoveMount(compose, composepkg.FirstService, "/data")
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Save(&stack.Stack{Name: "stopped-app", Compose: unmounted}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.handleVolumeDelete(rec, httptest.NewRequest(http.MethodDelete, "/api/volumes/media", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("after unmount status = %d, want 200; body = %q", rec.Code, rec.Body.String())
	}
}

func TestHandleVolumesRejectsInvalidInputWith400(t *testing.T) {
	be := &fakeVolumeBackend{}
	srv := &server{
		backends:  map[string]engine.Backend{"podman": be},
		defEngine: "podman",
	}

	for _, body := range []string{
		`null`,
		`{"name":"bad..name"}`,
		`{"name":"good","kind":"nfs","server":"127.0.0.1,suid","path":"/srv"}`,
		`{"name":"good","kind":"nfs","server":"127.0.0.1","path":"/srv,suid"}`,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/volumes", strings.NewReader(body))
		srv.handleVolumes(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s status = %d, want 400; body = %q", body, rec.Code, rec.Body.String())
		}
	}

	be.createErr = fmt.Errorf("%w: smb: no stored password for alice@127.0.0.1 -- enter one", engine.ErrInvalidInput)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/volumes", strings.NewReader(`{"name":"smb-vol","kind":"smb","server":"127.0.0.1","path":"share","user":"alice"}`))
	srv.handleVolumes(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing SMB password status = %d, want 400; body = %q", rec.Code, rec.Body.String())
	}

	delRec := httptest.NewRecorder()
	srv.handleVolumeDelete(delRec, httptest.NewRequest(http.MethodDelete, "/api/volumes/bad..name", nil))
	if delRec.Code != http.StatusBadRequest {
		t.Fatalf("DELETE bad..name status = %d, want 400; body = %q", delRec.Code, delRec.Body.String())
	}
}
