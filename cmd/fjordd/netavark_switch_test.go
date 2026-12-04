package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

// Which buttons the System page gets, by podman's version and backend and
// whether netavark-migrate (with --no-start) is there.
func TestNetSwitchState(t *testing.T) {
	if runtime.GOOS != "freebsd" {
		t.Skip("switching is FreeBSD's")
	}
	tool := filepath.Join(t.TempDir(), "netavark-migrate")
	os.WriteFile(tool, nil, 0o755)
	oldTool, oldRun, oldMaj, oldBack := migrateTool, runMigrate, podmanMajor, podmanBackend
	t.Cleanup(func() { migrateTool, runMigrate, podmanMajor, podmanBackend = oldTool, oldRun, oldMaj, oldBack })
	migrateTool = tool
	version := "netavark-migrate 2 host json no-start\n"
	runMigrate = func(ctx context.Context, args ...string) ([]byte, int, error) { return []byte(version), 0, nil }
	s := &server{manager: stack.NewManager(t.TempDir())}

	cases := []struct {
		name            string
		major           int
		backend         string
		version         string
		running         bool
		canSwitch, back bool
		note            string
	}{
		{"podman 5 on CNI", 5, "cni", version, false, true, false, ""},
		{"podman 5 on netavark", 5, "netavark", version, false, false, true, ""},
		{"podman 6", 6, "netavark", version, false, false, false, "Podman 6 has no CNI"},
		{"no --no-start", 5, "cni", "netavark-migrate 2 host json\n", false, false, false, "needs netavark-migrate"},
		{"a switch running", 5, "cni", version, true, false, false, ""},
	}
	for _, c := range cases {
		podmanMajor = func(context.Context) int { return c.major }
		podmanBackend = func(context.Context) string { return c.backend }
		version = c.version
		nvSwitch.mu.Lock()
		nvSwitch.running = c.running
		nvSwitch.mu.Unlock()
		st := s.netSwitchState(context.Background())
		if st.CanSwitch != c.canSwitch || st.CanBack != c.back || !strings.Contains(st.Note, c.note) {
			t.Errorf("%s: switch %v back %v note %q", c.name, st.CanSwitch, st.CanBack, st.Note)
		}
	}
	nvSwitch.mu.Lock()
	nvSwitch.running = false
	nvSwitch.mu.Unlock()
}

// netavark-migrate restarts podman_service, which keeps the tool's output
// open after the tool exits: the switch reads the report and moves on.
func TestMigrateSwitchDoesNotWaitForADaemon(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "netavark-migrate")
	script := "#!/bin/sh\n" +
		"echo '{\"version\":2,\"action\":\"switch\",\"ok\":true,\"changed\":true,\"backend\":{\"changed\":true,\"from\":\"cni\",\"to\":\"netavark\"}}'\n" +
		"echo restarting podman_service >&2\n" +
		"sleep 30 &\n" +
		"exit 0\n"
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldTool, oldDelay := migrateTool, migrateWaitDelay
	t.Cleanup(func() { migrateTool, migrateWaitDelay = oldTool, oldDelay })
	migrateTool, migrateWaitDelay = tool, 500*time.Millisecond
	var log strings.Builder
	start := time.Now()
	rep, code, err := migrateSwitch(context.Background(), "switch", &log)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("waited %v for a daemon's output", took)
	}
	if err != nil || code != 0 || rep == nil || rep.Backend.To != "netavark" {
		t.Fatalf("report %+v, code %d, err %v", rep, code, err)
	}
	if !strings.Contains(log.String(), "restarting podman_service") {
		t.Errorf("the tool's own log did not reach the output: %q", log.String())
	}
}

type netSwitchFakeBackend struct {
	engine.Backend
	upCalls int
}

func (f *netSwitchFakeBackend) Up(context.Context, *stack.Stack) (io.ReadCloser, error) {
	f.upCalls++
	return io.NopCloser(strings.NewReader("started\n")), nil
}

func TestRunNetSwitchEnsuresCNIPfBeforeStartingStacks(t *testing.T) {
	oldMigrate, oldEnsure := migrateSwitch, ensureCNIPf
	t.Cleanup(func() { migrateSwitch, ensureCNIPf = oldMigrate, oldEnsure })

	var events []string
	migrateSwitch = func(_ context.Context, cmd string, _ io.Writer) (*migrateReport, int, error) {
		events = append(events, "migrate:"+cmd)
		return &migrateReport{Version: 2, OK: true}, 0, nil
	}
	ensureCNIPf = func(_ context.Context, _ *server, out io.Writer) error {
		events = append(events, "ensureCNIPf")
		io.WriteString(out, "Added CNI pf anchors to /etc/pf.conf and reloaded pf.\n")
		return nil
	}

	be := &netSwitchFakeBackend{Backend: engine.Unavailable("fake")}
	s := &server{
		manager:   stack.NewManager(t.TempDir()),
		backends:  map[string]engine.Backend{"fake": be},
		defEngine: "fake",
		live:      newLiveStatus(),
	}
	if err := s.manager.Save(&stack.Stack{Name: "app", Compose: "services:\n  web:\n    image: x\n"}); err != nil {
		t.Fatal(err)
	}
	_ = s.manager.EnsureState("app")
	_ = s.manager.SetEngine("app", "fake")

	// Switching to netavark must not invoke ensureCNIPf.
	var outNetavark strings.Builder
	if res := s.runNetSwitch(&outNetavark, "netavark", []string{"app"}); res != "ok" {
		t.Fatalf("switch to netavark = %q, want ok\n%s", res, outNetavark.String())
	}
	if strings.Join(events, ",") != "migrate:switch" {
		t.Fatalf("netavark switch events = %v, want [migrate:switch]", events)
	}

	// Switching back to CNI must ensure CNI pf rules before starting stacks.
	events = nil
	var outCNI strings.Builder
	if res := s.runNetSwitch(&outCNI, "cni", []string{"app"}); res != "ok" {
		t.Fatalf("switch to cni = %q, want ok\n%s", res, outCNI.String())
	}
	if strings.Join(events, ",") != "migrate:back,ensureCNIPf" || be.upCalls != 2 {
		t.Fatalf("cni switch events=%v upCalls=%d", events, be.upCalls)
	}
	if !strings.Contains(outCNI.String(), "Added CNI pf anchors") {
		t.Errorf("expected CNI pf note in output:\n%s", outCNI.String())
	}

	// If ensureCNIPf fails, runNetSwitch reports the failure clearly instead of ok.
	ensureCNIPf = func(_ context.Context, _ *server, _ io.Writer) error {
		return errors.New("pfctl validation failed")
	}
	var outFail strings.Builder
	if res := s.runNetSwitch(&outFail, "cni", nil); res != "failed" {
		t.Fatalf("switch to cni on pf error = %q, want failed\n%s", res, outFail.String())
	}
	if !strings.Contains(outFail.String(), "pfctl validation failed") || !strings.Contains(outFail.String(), "[error]") {
		t.Errorf("expected clear pf error in output:\n%s", outFail.String())
	}
}
