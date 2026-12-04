package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/stack"
)

func TestErrorWatchAcrossReads(t *testing.T) {
	w := &errorWatch{}
	w.Write([]byte("recreating web\n[err"))
	w.Write([]byte("or] web was not given the saved changes\n"))
	if !w.seen {
		t.Error("[error] split across two writes was missed")
	}
	clean := &errorWatch{}
	clean.Write([]byte("[warn] recreate refused; retrying\ndone\n"))
	if clean.seen {
		t.Error("a [warn] counted as an error")
	}
}

func TestThenStreamRunsInOrder(t *testing.T) {
	started := false
	s := thenStream(io.NopCloser(strings.NewReader("first\n")), func() (io.ReadCloser, error) {
		started = true
		return io.NopCloser(strings.NewReader("second\n")), nil
	})
	buf := make([]byte, 6)
	n, _ := s.Read(buf)
	if started || string(buf[:n]) != "first\n" {
		t.Fatalf("second began before first ended (read %q)", buf[:n])
	}
	rest, _ := io.ReadAll(s)
	if !started || string(rest) != "second\n" {
		t.Errorf("then got %q", rest)
	}
}

// A failed apply leaves the changes pending; a clean one clears exactly what
// it applied.
func TestPendingClearedOnlyOnSuccess(t *testing.T) {
	s := &server{manager: stack.NewManager(t.TempDir())}
	if err := s.manager.Save(&stack.Stack{Name: "app", Compose: "services:\n  web:\n    image: x\n  db:\n    image: y\n"}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.EnsureState("app"); err != nil {
		t.Fatal(err)
	}
	s.recordPending("app", []string{"web", "db"})
	pending := func() []string { st, _ := s.manager.LoadState("app"); return st.PendingServices }
	if !slices.Equal(pending(), []string{"db", "web"}) {
		t.Fatalf("recorded %v", pending())
	}

	io.ReadAll(s.clearPendingAfter("app", []string{"web"}, s.pending.now(), io.NopCloser(strings.NewReader("\n[error] web was not given the saved changes\n"))))
	if !slices.Equal(pending(), []string{"db", "web"}) {
		t.Errorf("after a failed apply: %v, want both still pending", pending())
	}
	io.ReadAll(s.clearPendingAfter("app", []string{"web"}, s.pending.now(), io.NopCloser(strings.NewReader("recreated web\n"))))
	if !slices.Equal(pending(), []string{"db"}) {
		t.Errorf("after applying web: %v, want [db]", pending())
	}
	io.ReadAll(s.clearPendingAfter("app", nil, s.pending.now(), io.NopCloser(strings.NewReader("updated everything\n"))))
	if len(pending()) != 0 {
		t.Errorf("after a whole-stack update: %v, want none", pending())
	}
}

// A save during an update stays pending after it: the update read the
// stack before the save, so it did not apply it. Clearing everything at the
// end dropped the banner for edits never applied.
func TestPendingSavedDuringAnUpdateStays(t *testing.T) {
	s := &server{manager: stack.NewManager(t.TempDir())}
	if err := s.manager.Save(&stack.Stack{Name: "app", Compose: "services:\n  web:\n    image: x\n  db:\n    image: y\n"}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.EnsureState("app"); err != nil {
		t.Fatal(err)
	}
	pending := func() []string { st, _ := s.manager.LoadState("app"); return st.PendingServices }
	s.recordPending("app", []string{"web"})
	read := s.pending.now()                       // the update reads the stack
	s.recordPending("app", []string{"db", "web"}) // a save lands while it runs
	io.ReadAll(s.clearPendingAfter("app", nil, read, io.NopCloser(strings.NewReader("updated everything\n"))))
	if !slices.Equal(pending(), []string{"db", "web"}) {
		t.Errorf("after the update: %v, want [db web] -- both saved after it read the stack", pending())
	}
	io.ReadAll(s.clearPendingAfter("app", nil, s.pending.now(), io.NopCloser(strings.NewReader("updated everything\n"))))
	if len(pending()) != 0 {
		t.Errorf("after the next update: %v, want none", pending())
	}
}

// The first [error] line is kept, whole, however the chunks fall.
func TestErrorWatchKeepsTheFirstLine(t *testing.T) {
	w := &errorWatch{}
	w.Write([]byte("pulling\n[err"))
	w.Write([]byte("or] pull: no space left "))
	w.Write([]byte("on device\n[error] a second one\n"))
	if got := w.Message(); got != "pull: no space left on device" {
		t.Errorf("message %q", got)
	}
	none := &errorWatch{}
	none.Write([]byte("all fine\n"))
	if none.Message() != "" {
		t.Errorf("no error, got %q", none.Message())
	}
}

// An action that ends in an [error] is remembered on the stack, with the
// reason; the next clean one forgets it.
func TestRecordOutcome(t *testing.T) {
	s := &server{manager: stack.NewManager(t.TempDir()), hist: history.New(t.TempDir())}
	if err := s.manager.Save(&stack.Stack{Name: "app", Compose: "services:\n  web:\n    image: x\n"}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.EnsureState("app"); err != nil {
		t.Fatal(err)
	}
	failure := func() *stack.Failure { st, _ := s.manager.LoadState("app"); return st.LastFailure }
	out, _ := io.ReadAll(s.recordOutcome("app", "install", newNote(history.Install, history.ByYou), io.NopCloser(strings.NewReader("$ podman pull x\n[error] pull: no space left on device\n"))))
	if !strings.Contains(string(out), "[error] pull") {
		t.Errorf("the stream must pass through unchanged, got %q", out)
	}
	f := failure()
	if f == nil || f.Action != "install" || f.Message != "pull: no space left on device" || f.At.IsZero() {
		t.Fatalf("after a failed install: %+v", f)
	}
	io.ReadAll(s.recordOutcome("app", "up", newNote(history.Start, history.ByCLI), io.NopCloser(strings.NewReader("$ podman start web\n"))))
	if failure() != nil {
		t.Errorf("a clean start must clear the failure, got %+v", failure())
	}
	// Both are in the stack's History, newest first.
	h := s.hist.Stack("app", 0)
	if len(h) != 2 || h[0].Action != history.Start || h[0].Trigger != history.ByCLI || h[0].Result != history.OK ||
		h[1].Action != history.Install || h[1].Result != history.Failed || h[1].Message != "pull: no space left on device" {
		t.Fatalf("history: %+v", h)
	}
	// No note, no entry.
	io.ReadAll(s.recordOutcome("app", "down", nil, io.NopCloser(strings.NewReader(""))))
	if len(s.hist.Stack("app", 0)) != 2 {
		t.Error("an action without a note was written")
	}
}

// Dismiss forgets the failure on disk, so it stays gone after a reload.
func TestDismissFailureForgetsIt(t *testing.T) {
	s := &server{manager: stack.NewManager(t.TempDir())}
	if err := s.manager.Save(&stack.Stack{Name: "app", Compose: "services:\n  web:\n    image: x\n"}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.EnsureState("app"); err != nil {
		t.Fatal(err)
	}
	st, _ := s.manager.LoadState("app")
	st.LastFailure = &stack.Failure{Action: "update", Message: "web is gone since the update"}
	if err := s.manager.SaveState("app", st); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleStackRoutes(w, httptest.NewRequest(http.MethodPost, "/api/stacks/app/dismiss-failure", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if st, _ := s.manager.LoadState("app"); st.LastFailure != nil {
		t.Errorf("failure still recorded: %+v", st.LastFailure)
	}
	w = httptest.NewRecorder()
	s.handleStackRoutes(w, httptest.NewRequest(http.MethodPost, "/api/stacks/nope/dismiss-failure", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown stack: status %d, want 404", w.Code)
	}
}

// The changes are applied once the containers are recreated, which is when
// the stay-up check starts: the stack reads as idle from then on, and a
// check that fails (a crash, or someone stopping the app) is about the app,
// not about whether it got the saved config.
func TestPendingClearedWhenTheCheckStarts(t *testing.T) {
	s := &server{manager: stack.NewManager(t.TempDir())}
	s.manager.Save(&stack.Stack{Name: "app", Compose: "services:\n  web:\n    image: x\n"})
	s.manager.EnsureState("app")
	pending := func() []string { st, _ := s.manager.LoadState("app"); return st.PendingServices }

	s.recordPending("app", []string{"web"})
	pr, pw := io.Pipe()
	stream := s.clearPendingAfter("app", []string{"web"}, s.pending.now(), pr)
	done := make(chan struct{})
	go func() { io.ReadAll(stream); close(done) }()
	pw.Write([]byte("recreated web\n" + engine.WatchStartPrefix + "web stays up for 1m0s\n"))
	for i := 0; i < 100 && len(pending()) > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if len(pending()) != 0 {
		t.Errorf("once the check started: %v, want none pending", pending())
	}
	pw.Write([]byte("[error] web keeps crashing\n"))
	pw.Close()
	<-done
	if len(pending()) != 0 {
		t.Errorf("after the check failed: %v, want none pending", pending())
	}

	// An [error] before the check: the recreate itself failed.
	s.recordPending("app", []string{"web"})
	io.ReadAll(s.clearPendingAfter("app", []string{"web"}, s.pending.now(), io.NopCloser(strings.NewReader("[error] web was not given the saved changes\n"+engine.WatchStartPrefix+"web stays up\n"))))
	if !slices.Equal(pending(), []string{"web"}) {
		t.Errorf("after a failed recreate: %v, want web pending", pending())
	}
}

type fakeRecreatorBackend struct {
	engine.Backend
	recreated [][]string
	upCalls   int
}

func (f *fakeRecreatorBackend) Up(ctx context.Context, st *stack.Stack) (io.ReadCloser, error) {
	f.upCalls++
	return io.NopCloser(strings.NewReader("up\n")), nil
}

func (f *fakeRecreatorBackend) Recreate(ctx context.Context, st *stack.Stack, services []string) (io.ReadCloser, error) {
	f.recreated = append(f.recreated, append([]string(nil), services...))
	return io.NopCloser(strings.NewReader(engine.WatchStartPrefix + strings.Join(services, ", ") + " stays up\n")), nil
}

func TestStackSaveAndUpAppliesDirectorPendingServices(t *testing.T) {
	be := &fakeRecreatorBackend{Backend: engine.Unavailable("fake")}
	s := &server{
		manager:   stack.NewManager(t.TempDir()),
		backends:  map[string]engine.Backend{"fake": be},
		defEngine: "fake",
		live:      newLiveStatus(),
	}
	const compose = "services:\n  web:\n    image: x\n  db:\n    image: y\n"
	const dir1 = "options:\n  - virtualnet: ':<random> default'\n  - nat:\nservices:\n  web:\n    name: aj_web\n    options:\n      - expose: '8080:80 proto:tcp'\n  db:\n    name: aj_db\n"
	if err := s.manager.Save(&stack.Stack{Name: "aj", Compose: compose, Director: dir1, Makejail: "OPTION from=x\n"}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.EnsureState("aj"); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.SetEngine("aj", "fake"); err != nil {
		t.Fatal(err)
	}

	// Edit only web's director options; compose stays identical.
	const dir2 = "options:\n  - virtualnet: ':<random> default'\n  - nat:\nservices:\n  web:\n    name: aj_web\n    options:\n      - expose: '8081:80 proto:tcp'\n  db:\n    name: aj_db\n"
	body := `{"compose":"services:\n  web:\n    image: x\n  db:\n    image: y\n","director":"options:\n  - virtualnet: ':<random> default'\n  - nat:\nservices:\n  web:\n    name: aj_web\n    options:\n      - expose: '8081:80 proto:tcp'\n  db:\n    name: aj_db\n"}`
	req := httptest.NewRequest(http.MethodPost, "/api/stacks/aj/save", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.handleStackRoutes(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("save status %d: %s", w.Code, w.Body.String())
	}

	st, err := s.manager.Get("aj")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.pendingFor(st); !slices.Equal(got, []string{"web"}) {
		t.Fatalf("pendingFor after per-service director edit = %v, want [web] (director=%q)", got, st.Director)
	}

	// Apply Changes via POST /api/stacks/aj/up must invoke Recreate([web]), not Up.
	upReq := httptest.NewRequest(http.MethodPost, "/api/stacks/aj/up", nil)
	upW := httptest.NewRecorder()
	s.handleStackRoutes(upW, upReq)
	if upW.Code != http.StatusOK {
		t.Fatalf("up status %d: %s", upW.Code, upW.Body.String())
	}
	if be.upCalls != 0 {
		t.Errorf("expected Recreate rather than Up, got upCalls=%d", be.upCalls)
	}
	if len(be.recreated) != 1 || !slices.Equal(be.recreated[0], []string{"web"}) {
		t.Errorf("recreated = %+v, want [[web]]", be.recreated)
	}
	if state, _ := s.manager.LoadState("aj"); len(state.PendingServices) != 0 {
		t.Errorf("pending_services not cleared after apply: %v", state.PendingServices)
	}

	// Project-level director options change marks all director services pending, even without compose.
	if err := s.manager.Save(&stack.Stack{Name: "native", Director: dir2}); err != nil {
		t.Fatal(err)
	}
	_ = s.manager.EnsureState("native")
	_ = s.manager.SetEngine("native", "fake")
	nativeSave := `{"director":"options:\n  - virtualnet: 'ajnet:<random> default'\n  - nat:\nservices:\n  web:\n    name: aj_web\n    options:\n      - expose: '8081:80 proto:tcp'\n  db:\n    name: aj_db\n"}`
	nw := httptest.NewRecorder()
	s.handleStackRoutes(nw, httptest.NewRequest(http.MethodPost, "/api/stacks/native/save", strings.NewReader(nativeSave)))
	if nw.Code != http.StatusOK {
		t.Fatalf("native save status %d: %s", nw.Code, nw.Body.String())
	}
	nativeSt, _ := s.manager.Get("native")
	if got := s.pendingFor(nativeSt); !slices.Equal(got, []string{"db", "web"}) {
		t.Errorf("pendingFor on native director project-level edit = %v, want [db web]", got)
	}
}

func TestDirectorEnvExpansionsAndNonMappingServices(t *testing.T) {
	// C.1: ${VAR-default}, ${VAR?err}, ${VAR+alt}, and $FOO word boundary ($FOOBAR must not match FOO).
	dirA := "services:\n  web:\n    name: aj_web\n    options:\n      - expose: !ENV '${WEB_PORT-8080}:80'\n      - setenv: !ENV 'FLAG=${FLAG+on}'\n      - setenv: !ENV 'REQ=${REQ?missing}'\n      - setenv: !ENV 'OTHER=$FOOBAR'\n  db:\n    name: aj_db\n    options:\n      - setenv: !ENV 'PLAIN=$FOO'\n"
	if got := changedDirectorServices(dirA, "WEB_PORT=8080\nFOO=1\n", "", dirA, "WEB_PORT=8081\nFOO=1\n", "", nil); !slices.Equal(got, []string{"web"}) {
		t.Errorf("changedDirectorServices(${VAR-default}) = %v, want [web]", got)
	}
	if got := changedDirectorServices(dirA, "FLAG=1\nFOO=1\n", "", dirA, "FLAG=2\nFOO=1\n", "", nil); !slices.Equal(got, []string{"web"}) {
		t.Errorf("changedDirectorServices(${VAR+alt}) = %v, want [web]", got)
	}
	if got := changedDirectorServices(dirA, "REQ=a\nFOO=1\n", "", dirA, "REQ=b\nFOO=1\n", "", nil); !slices.Equal(got, []string{"web"}) {
		t.Errorf("changedDirectorServices(${VAR?err}) = %v, want [web]", got)
	}
	if got := changedDirectorServices(dirA, "FOO=1\n", "", dirA, "FOO=2\n", "", nil); !slices.Equal(got, []string{"db"}) {
		t.Errorf("changedDirectorServices($FOO vs $FOOBAR) = %v, want [db]", got)
	}

	// C.3: non-mapping service entries must be ignored by directorServiceNamesFromYAML and pendingFor.
	dirWithNull := "services:\n  web:\n    name: aj_web\n  empty: null\n  scalar: invalid\n"
	if names := directorServiceNamesFromYAML(dirWithNull); !slices.Equal(names, []string{"web"}) {
		t.Errorf("directorServiceNamesFromYAML = %v, want [web]", names)
	}
	s := &server{manager: stack.NewManager(t.TempDir())}
	if err := s.manager.Save(&stack.Stack{Name: "aj", Director: dirWithNull}); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.EnsureState("aj"); err != nil {
		t.Fatal(err)
	}
	s.recordPending("aj", []string{"web", "empty", "scalar"})
	st, err := s.manager.Get("aj")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.pendingFor(st); !slices.Equal(got, []string{"web"}) {
		t.Errorf("pendingFor with non-mapping service entries = %v, want [web]", got)
	}
}
