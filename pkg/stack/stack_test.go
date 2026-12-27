package stack

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMigrateEngineRecordsOnlyMissing(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	for _, n := range []string{"old", "new"} {
		os.MkdirAll(filepath.Join(dir, n), 0o755)
		os.WriteFile(filepath.Join(dir, n, "compose.yaml"), []byte("services: {}\n"), 0o644)
	}
	m.SaveState("new", &State{SchemaVersion: stateSchemaVersion, Engine: "appjail"})
	migrated, err := m.MigrateEngine("podman")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrated) != 1 || migrated[0] != "old" {
		t.Fatalf("migrated = %v, want [old]", migrated)
	}
	if st, _ := m.LoadState("old"); st == nil || st.Engine != "podman" {
		t.Fatalf("old: engine not recorded: %+v", st)
	}
	if st, _ := m.LoadState("new"); st.Engine != "appjail" {
		t.Fatalf("new: engine changed to %q", st.Engine)
	}
}

func TestAllocateNameSlugsAndSuffixes(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	alloc := func(name, fallback string) string {
		id, release := m.AllocateName(name, fallback)
		release()
		return id
	}
	if got := alloc("Tautulli 4K", "tautulli"); got != "tautulli-4k" {
		t.Fatalf("slug = %q", got)
	}
	if got := alloc("!!!", "radarr"); got != "radarr" {
		t.Fatalf("fallback = %q", got)
	}
	os.MkdirAll(filepath.Join(dir, "radarr"), 0o755)
	if got := alloc("Radarr", "radarr"); got != "radarr-2" {
		t.Fatalf("second radarr = %q, want radarr-2", got)
	}
	os.RemoveAll(filepath.Join(dir, "radarr"))
	if got := alloc("Radarr", "radarr"); got != "radarr" {
		t.Fatalf("after delete = %q, want radarr (name is free again)", got)
	}
}

// A handed-out id is taken until released, then free again if no stack was
// saved under it (the install failed before its Save).
func TestAllocateNameHoldsUntilRelease(t *testing.T) {
	m := NewManager(t.TempDir())
	first, release := m.AllocateName("Radarr", "radarr")
	if second, _ := m.AllocateName("Radarr", "radarr"); second != "radarr-2" || first != "radarr" {
		t.Fatalf("held: %q then %q", first, second)
	}
	release()
	if again, _ := m.AllocateName("Radarr", "radarr"); again != "radarr" {
		t.Errorf("after release = %q, want radarr", again)
	}
}

// Saving a director stack again leaves an unchanged Makejail alone: director
// rebuilds every service built from it when the file is newer than its last
// run (a rollback of one sidecar restarted the app, netlab 2026-10-18).
func TestSaveKeepsUnchangedMakejail(t *testing.T) {
	m := NewManager(t.TempDir())
	st := &Stack{Name: "aj", Director: "services:\n  web:\n    name: aj_web\n", Makejail: "OPTION from=ghcr.io/x/web:${tag}\n"}
	if err := m.Save(st); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(st.Dir, "Makejail")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	st.Director = "services:\n  web:\n    name: aj_web\n    arguments:\n      - tag: 'pkg'\n"
	if err := m.Save(st); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || !fi.ModTime().Equal(old) {
		t.Fatalf("the Makejail was rewritten: %v %v", fi.ModTime(), err)
	}
	st.Makejail = "OPTION from=ghcr.io/x/web2:${tag}\n"
	if err := m.Save(st); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != st.Makejail {
		t.Fatalf("a changed Makejail was not written: %q", b)
	}
}

// Installs at the same time asking for one name each get their own id. The
// name used to be free until the first one's Save, so both got "radarr" and
// the second install wrote over the first.
func TestAllocateNameConcurrentInstallsGetTheirOwnIDs(t *testing.T) {
	m := NewManager(t.TempDir())
	ids := make([]string, 20)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[i], _ = m.AllocateName("Radarr", "radarr")
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("%q handed out twice: %v", id, ids)
		}
		seen[id] = true
	}
}

func TestValidNameRejectsFlagReservedAndOverlong(t *testing.T) {
	maxName := strings.Repeat("a", 63)
	for _, ok := range []string{"a", "0", "app-1_2", maxName} {
		if !ValidName(ok) {
			t.Errorf("ValidName(%q) = false, want true", ok)
		}
	}
	tooLong := strings.Repeat("a", 64)
	for _, bad := range []string{"", "-leadingdash", "_leadingunderscore", "reorder", "REORDER", "Reorder", tooLong, "..", "a/b", "a b"} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true, want false", bad)
		}
	}

	m := NewManager(t.TempDir())
	for _, bad := range []string{"-leadingdash", "_lead", "reorder", "REORDER", tooLong} {
		if err := m.Save(&Stack{Name: bad, Compose: "services: {}\n"}); err != ErrInvalidName {
			t.Errorf("Save(%q) = %v, want ErrInvalidName", bad, err)
		}
		if _, err := m.Get(bad); err != ErrInvalidName {
			t.Errorf("Get(%q) = %v, want ErrInvalidName", bad, err)
		}
		if err := m.SaveState(bad, &State{SchemaVersion: stateSchemaVersion}); err != ErrInvalidName {
			t.Errorf("SaveState(%q) = %v, want ErrInvalidName", bad, err)
		}
		if _, err := m.LoadState(bad); err != ErrInvalidName {
			t.Errorf("LoadState(%q) = %v, want ErrInvalidName", bad, err)
		}
	}

	// Delete still refuses leading dash, leading underscore, and overlong names,
	// while remaining able to remove a pre-existing legacy "reorder" dir.
	for _, bad := range []string{"-leadingdash", "_lead", tooLong} {
		if err := m.Delete(bad); err != ErrInvalidName {
			t.Errorf("Delete(%q) = %v, want ErrInvalidName", bad, err)
		}
	}
	legacyReorder := filepath.Join(m.StacksDir, "reorder")
	if err := os.MkdirAll(legacyReorder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete("reorder"); err != nil {
		t.Errorf("Delete(legacy reorder) = %v, want nil", err)
	}
}

func TestAllocateAndNextNameStayReservedSafeAndWithinLimit(t *testing.T) {
	m := NewManager(t.TempDir())
	if got := m.NextName("Reorder", "reorder"); got != "stack" {
		t.Fatalf("NextName(reorder) = %q, want stack", got)
	}
	id, release := m.AllocateName("Reorder", "reorder")
	release()
	if id != "stack" {
		t.Fatalf("AllocateName(reorder) = %q, want stack", id)
	}

	base := strings.Repeat("a", 62)
	if err := os.MkdirAll(filepath.Join(m.StacksDir, base), 0o755); err != nil {
		t.Fatal(err)
	}
	next := m.NextName(base, "fallback")
	if !ValidName(next) || len(next) > 63 || !strings.HasSuffix(next, "-2") {
		t.Fatalf("NextName(62-char colliding) = %q (len=%d)", next, len(next))
	}
	got, rel2 := m.AllocateName(base, "fallback")
	rel2()
	if got != next {
		t.Fatalf("AllocateName(62-char colliding) = %q, want %q", got, next)
	}
}

func TestListAndMigrateEngineSkipInvalidDirs(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)

	// Place legacy/scratch invalid directories alongside valid stacks.
	for _, n := range []string{"_scratch", "reorder", "valid-old", "valid-new"} {
		if err := os.MkdirAll(filepath.Join(dir, n), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n, "compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.SaveState("valid-new", &State{SchemaVersion: stateSchemaVersion, Engine: "appjail"}); err != nil {
		t.Fatal(err)
	}

	stacks, err := m.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(stacks) != 2 {
		t.Fatalf("List() returned %d stacks, want 2: %+v", len(stacks), stacks)
	}
	seen := map[string]bool{}
	for _, s := range stacks {
		seen[s.Name] = true
	}
	if !seen["valid-old"] || !seen["valid-new"] {
		t.Fatalf("List() names = %v, want valid-old and valid-new only", seen)
	}

	migrated, err := m.MigrateEngine("podman")
	if err != nil {
		t.Fatalf("MigrateEngine() error = %v", err)
	}
	if len(migrated) != 1 || migrated[0] != "valid-old" {
		t.Fatalf("MigrateEngine() = %v, want [valid-old]", migrated)
	}
	if st, err := m.LoadState("valid-old"); err != nil || st == nil || st.Engine != "podman" {
		t.Fatalf("valid-old state = (%+v, %v), want Engine=podman", st, err)
	}
}
