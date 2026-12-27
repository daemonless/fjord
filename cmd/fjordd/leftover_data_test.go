package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/engine"
)

// mountingEngine is an engine whose containers mount the given host paths --
// one fjord does not manage, as on jupiter.
type mountingEngine struct {
	engine.Backend
	paths []string
}

func (m mountingEngine) HostMounts(context.Context) ([]string, error) { return m.paths, nil }

// The delete fixture, plus: a folder nothing uses (a deleted stack's), one a
// non-fjord container mounts, and a hidden one.
func leftoverFixture(t *testing.T) (*server, string) {
	s, root := deleteFixture(t)
	apps := filepath.Join(root, "apps")
	for _, d := range []string{"oldapp/config", "ansible-svc", ".zfs"} {
		os.MkdirAll(filepath.Join(apps, d), 0o755)
	}
	os.WriteFile(filepath.Join(apps, "oldapp/config/db"), make([]byte, 500), 0o644)
	s.backends = map[string]engine.Backend{
		"podman": mountingEngine{engine.Unavailable("podman"), []string{filepath.Join(apps, "ansible-svc")}},
	}
	return s, root
}

func TestLeftoversOnlyUnusedFolders(t *testing.T) {
	s, root := leftoverFixture(t)
	found, err := s.findLeftovers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Folders) != 1 || found.Folders[0].Path != filepath.Join(root, "apps/oldapp") || found.Folders[0].Bytes != 500 {
		t.Fatalf("want only apps/oldapp, got %+v", found.Folders)
	}
	if len(found.Unchecked) != 0 {
		t.Errorf("unchecked: %v", found.Unchecked)
	}
}

// An engine that cannot list its containers' mounts is named, so the page
// can say a folder may still be in use.
func TestLeftoversNameUncheckedEngines(t *testing.T) {
	s, _ := leftoverFixture(t)
	s.backends["appjail"] = engine.Unavailable("appjail")
	found, _ := s.findLeftovers(context.Background())
	if len(found.Unchecked) != 1 || found.Unchecked[0] != "appjail" {
		t.Errorf("unchecked: %v", found.Unchecked)
	}
}

// Only a folder on the list, as worked out now, can be removed.
func TestLeftoverRemove(t *testing.T) {
	s, root := leftoverFixture(t)
	post := func(path string) int {
		rec := httptest.NewRecorder()
		s.handleLeftovers(rec, httptest.NewRequest("POST", "/api/maintenance/leftovers", strings.NewReader(`{"path":"`+path+`"}`)))
		return rec.Code
	}
	for _, refused := range []string{"apps/ansible-svc", "apps/notes", "apps/linky", "media", ".."} {
		if code := post(filepath.Join(root, refused)); code != 409 {
			t.Errorf("%s: %d, want 409", refused, code)
		}
	}
	if code := post(filepath.Join(root, "apps/oldapp")); code != 204 {
		t.Fatalf("oldapp: %d", code)
	}
	if _, err := os.Stat(filepath.Join(root, "apps/oldapp")); err == nil {
		t.Error("oldapp still there")
	}
	for _, stays := range []string{"apps/ansible-svc", "apps/notes", "elsewhere", "media"} {
		if _, err := os.Stat(filepath.Join(root, stays)); err != nil {
			t.Errorf("%s was removed", stays)
		}
	}
}

// A system folder is never an App data location (review 1.2): the left-over
// list showed /var's folders with a Delete button that removes as root.
func TestStorageRefusesSystemFolders(t *testing.T) {
	s := &server{fjordRoot: filepath.Join(t.TempDir(), "var", "db", "fjord")}
	os.MkdirAll(s.fjordRoot, 0o755)
	post := func(loc string) int {
		rec := httptest.NewRecorder()
		s.handleStorageSettings(rec, httptest.NewRequest("POST", "/api/settings/storage", strings.NewReader(`{"locations":["`+loc+`"]}`)))
		return rec.Code
	}
	for _, bad := range []string{"/", "/var", "/etc/", "/usr/local", "/home", "/var/db", filepath.Dir(s.fjordRoot)} {
		if code := post(bad); code != 400 {
			t.Errorf("%s accepted (%d)", bad, code)
		}
	}
	if code := post("/containers"); code != 200 {
		t.Errorf("/containers refused (%d)", code)
	}
}

// One set by hand in the settings file before this check is still never
// listed from.
func TestLeftoversSkipASystemLocation(t *testing.T) {
	s, _ := leftoverFixture(t)
	if err := updateSettings(s.fjordRoot, func(st *savedSettings) { st.AppData = []string{"/var"} }); err != nil {
		t.Fatal(err)
	}
	found, _ := s.findLeftovers(context.Background())
	for _, f := range found.Folders {
		if strings.HasPrefix(f.Path, "/var/") {
			t.Fatalf("listed %s", f.Path)
		}
	}
}

// A mount named through a symlink is the folder it points at: in use, not
// left over.
func TestLeftoversSeeThroughSymlinks(t *testing.T) {
	s, root := leftoverFixture(t)
	link := filepath.Join(root, "via")
	if err := os.Symlink(filepath.Join(root, "apps"), link); err != nil {
		t.Fatal(err)
	}
	s.backends = map[string]engine.Backend{"podman": mountingEngine{engine.Unavailable("podman"),
		[]string{filepath.Join(root, "apps/ansible-svc"), filepath.Join(link, "oldapp/config")}}}
	found, _ := s.findLeftovers(context.Background())
	if len(found.Folders) != 0 {
		t.Errorf("listed an in-use folder: %+v", found.Folders)
	}
}

// Kept copies, pre-dataset safety folders, and in-flight deletion folders
// live beside app folders under App data and must never be flagged as
// orphaned leftovers.
func TestLeftoversSkipInternalDatasetDirs(t *testing.T) {
	s, root := leftoverFixture(t)
	apps := filepath.Join(root, "apps")
	for _, d := range []string{
		"notes.kept-2026-11-27-0530",
		"notes.pre-dataset-20261127-0530",
		"notes.deleting-1795774600",
	} {
		os.MkdirAll(filepath.Join(apps, d), 0o755)
	}
	found, err := s.findLeftovers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Folders) != 1 || found.Folders[0].Path != filepath.Join(apps, "oldapp") {
		t.Fatalf("internal dirs leaked into leftovers: %+v", found.Folders)
	}
}

// A SetAside folder that an active container mounts must never appear in
// leftovers or be removable via POST /api/maintenance/leftovers.
func TestLeftoversExcludesMountedSetAside(t *testing.T) {
	s, root := leftoverFixture(t)
	keptPath := filepath.Join(root, "apps", "notes.kept-2026-12-01")
	if err := os.MkdirAll(keptPath, 0o755); err != nil {
		t.Fatal(err)
	}
	recordKept(s.fjordRoot, keptRecord{Path: keptPath, Name: "notes", SetAside: true})
	s.backends = map[string]engine.Backend{
		"podman": mountingEngine{
			engine.Unavailable("podman"),
			[]string{filepath.Join(root, "apps/ansible-svc"), keptPath},
		},
	}

	found, err := s.findLeftovers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found.Folders {
		if f.Path == keptPath {
			t.Fatalf("mounted SetAside folder leaked into findLeftovers: %+v", f)
		}
	}

	rec := httptest.NewRecorder()
	s.handleLeftovers(rec, httptest.NewRequest("POST", "/api/maintenance/leftovers", strings.NewReader(`{"path":"`+keptPath+`"}`)))
	if rec.Code != 409 {
		t.Fatalf("expected 409 refusing deletion of mounted SetAside folder, got %d (%s)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(keptPath); err != nil {
		t.Fatalf("mounted SetAside folder was deleted: %v", err)
	}
}

// Removing a leftover dataset must scope kept-copy lookup to that live
// dataset so kept copies under another pool/parent sharing the same stack tag
// are left untouched.
func TestLeftoverRemoveScopesKeptCopiesByLiveDataset(t *testing.T) {
	s, root := leftoverFixture(t)
	var seenLive string
	var destroyed []string
	oldKept, oldDK, oldDD := listKeptCopiesFn, destroyKeptCopyFn, destroyDatasetFn
	t.Cleanup(func() {
		listKeptCopiesFn, destroyKeptCopyFn, destroyDatasetFn = oldKept, oldDK, oldDD
	})
	listKeptCopiesFn = func(_ context.Context, stack, liveName string) ([]dataset.KeptCopy, error) {
		seenLive = liveName
		return []dataset.KeptCopy{{Dataset: liveName + ".kept-1", Stack: stack}}, nil
	}
	destroyKeptCopyFn = func(_ context.Context, ds, _ string) (int64, error) {
		destroyed = append(destroyed, ds)
		return 0, nil
	}
	destroyDatasetFn = func(_ context.Context, ds, _ string) error {
		destroyed = append(destroyed, ds)
		return nil
	}
	err := s.removeLeftover(context.Background(), leftoverDir{
		dataDir: dataDir{Path: filepath.Join(root, "apps/oldapp"), Dataset: "tank/containers/oldapp"},
		Name:    "oldapp",
		tag:     "oldapp",
	})
	if err != nil {
		t.Fatalf("removeLeftover: %v", err)
	}
	if seenLive != "tank/containers/oldapp" {
		t.Fatalf("listKeptCopiesFn liveName = %q, want tank/containers/oldapp", seenLive)
	}
	if len(destroyed) != 2 || destroyed[0] != "tank/containers/oldapp.kept-1" || destroyed[1] != "tank/containers/oldapp" {
		t.Fatalf("unexpected destroy order: %v", destroyed)
	}
}
