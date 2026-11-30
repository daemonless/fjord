package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"
)

// The name's target is where Open goes. An app with its own address on a
// reachable network is named at that address and the port it listens on
// inside (the stashed mapping says which); one behind this host is named
// at the address the browser reached fjord at and the published port.
func TestInstallNameRequestFollowsOpen(t *testing.T) {
	lan := func(n string) bool { return n == "lan86" }
	own := &stack.Stack{Name: "craft-anything", Compose: "services:\n  craft-anything:\n    networks:\n      lan86:\n        ipv4_address: 192.168.86.14\n    x-fjord-published:\n      - \"${WEB_PORT}:80\"\nnetworks:\n  lan86:\n    external: true\nx-fjord:\n  web_port: \"${WEB_PORT}\"\n", Env: "WEB_PORT=8094\n"}
	st := engine.StackStatus{State: "running"}
	n, ok := installNameRequest(own, st, "craft-anything", "http://jupiter:3567", lan)
	if !ok || n.Address != "192.168.86.14" || n.Port != 80 || n.HTTPS || n.Label != "craft-anything" {
		t.Fatalf("own address: ok=%v %+v", ok, n)
	}
	behind := &stack.Stack{Name: "radarr", Compose: "services:\n  radarr:\n    ports:\n      - \"${WEB_PORT}:7878\"\nx-fjord:\n  web_port: \"${WEB_PORT}\"\n  web_https: true\n", Env: "WEB_PORT=7878\n"}
	n, ok = installNameRequest(behind, st, "movies", "https://192.168.4.103:3567", lan)
	if !ok || n.Address != "192.168.4.103" || n.Port != 7878 || !n.HTTPS || n.Label != "movies" {
		t.Fatalf("behind the host: ok=%v %+v", ok, n)
	}
	if _, ok := installNameRequest(&stack.Stack{Name: "db", Compose: "services:\n  db: {}\n"}, st, "db", "", lan); ok {
		t.Fatal("a stack with no page got a name request")
	}
}

// A Save during the stay-up check is not running yet: the name goes to the
// port the app was installed on, not the one saved. Without pending edits
// the stack read back wins, for an address keepAfter pinned.
func TestNameGoesToWhatRuns(t *testing.T) {
	compose := "services:\n  web:\n    ports:\n      - \"${WEB_PORT}:3000\"\nx-fjord:\n  web_port: \"${WEB_PORT}\"\n"
	installed := &stack.Stack{Name: "t", Compose: compose, Env: "WEB_PORT=3110\n"}
	saved := &stack.Stack{Name: "t", Compose: compose, Env: "WEB_PORT=3111\n",
		State: &stack.State{PendingServices: []string{"web"}}}
	st := engine.StackStatus{State: "running"}
	none := func(string) bool { return false }
	n, ok := installNameRequest(namedFrom(installed, saved), st, "t", "http://192.168.4.103:3567", none)
	if !ok || n.Port != 3110 {
		t.Fatalf("pending Save: ok=%v port %d, want 3110 (what runs)", ok, n.Port)
	}
	saved.State.PendingServices = nil
	if got := namedFrom(installed, saved); got != saved {
		t.Fatal("no pending edits: the stack read back is not the one named")
	}
}

// A provider that cannot reach the app yet is asked again, a few times,
// ten seconds apart: the stay-up check saw the process, a page can take
// longer. Any other refusal is final, and so is success.
func TestGiveNameRetriesWhileUnreachable(t *testing.T) {
	var probes, posts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/probe", func(w http.ResponseWriter, r *http.Request) {
		n := probes.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"reachable": n >= 3, "https": false})
	})
	mux.HandleFunc("/api/v1/hosts", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(405)
			return
		}
		posts.Add(1)
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		json.NewEncoder(w).Encode(map[string]any{"id": "h1", "name": in["name"], "ref": in["ref"], "target": in["target"]})
	})
	mux.HandleFunc("/api/v1/hosts/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(405) })
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	p := &provider{Stack: "rp", base: srv.URL, key: "k", pinPath: filepath.Join(t.TempDir(), "names-rp.json")}
	var slept []time.Duration
	sleep := func(d time.Duration) { slept = append(slept, d) }
	res := giveName(context.Background(), p, nameRequest{Stack: "app", Label: "app", Address: "192.168.86.14", Port: 80}, sleep)
	if res.Host == nil || res.Host.Name != "app" || posts.Load() != 1 {
		t.Fatalf("named after retries: %+v posts=%d", res, posts.Load())
	}
	if len(slept) != 2 || slept[0] != giveNameRetryDelays[0] || slept[1] != giveNameRetryDelays[1] {
		t.Fatalf("slept %v, want %v", slept, giveNameRetryDelays[:2])
	}
	// Reachable at once: no wait at all.
	probes.Store(10)
	slept = nil
	if res := giveName(context.Background(), p, nameRequest{Stack: "app2", Label: "app2", Address: "192.168.86.15", Port: 80}, sleep); res.Host == nil || len(slept) != 0 {
		t.Fatalf("reachable at once: %+v slept %v", res, slept)
	}
	// Never reachable: six tries, then the refusal with the address tried.
	probes.Store(-100)
	slept = nil
	res = giveName(context.Background(), p, nameRequest{Stack: "app3", Label: "app3", Address: "192.168.86.16", Port: 80}, sleep)
	if res.Host != nil || len(slept) != 5 || res.Error == "" {
		t.Fatalf("unreachable: %+v slept %d", res, len(slept))
	}
}

// What the install's Output says, so it reads the same as the rest of it.
func TestNoNameLine(t *testing.T) {
	st := &stack.Stack{Name: "7", State: &stack.State{DisplayName: "Craft Anything"}}
	if got := noNameLine(st, "rp cannot reach 192.168.86.14:80"); got != "[fjord] Craft Anything has no name yet: rp cannot reach 192.168.86.14:80. Give it one from the menu beside Open.\n" {
		t.Fatalf("%q", got)
	}
	if got := displayName(&stack.Stack{Name: "7"}); got != "7" {
		t.Fatalf("no display name: %q", got)
	}
}

// A service on the host's network publishes nothing: its page answers on the
// app's own port, not on the port it would have been published on.
func TestHostWebPort(t *testing.T) {
	published := "services:\n  app:\n    ports:\n      - \"${WEB_PORT}:3000\"\nx-fjord:\n  web_port: \"${WEB_PORT}\"\n"
	onHost := "services:\n  app:\n    network_mode: host\n    x-fjord-published:\n      - \"${WEB_PORT}:3000\"\nx-fjord:\n  web_port: \"${WEB_PORT}\"\n"
	literal := "services:\n  app:\n    network_mode: host\nx-fjord:\n  web_port: \"8123\"\n"
	for _, c := range []struct {
		name, compose string
		want          int
	}{
		{"published", published, 3131},
		{"host network", onHost, 3000},
		{"host network, a port of its own", literal, 8123},
	} {
		st := &stack.Stack{Name: "t", Compose: c.compose, Env: "WEB_PORT=3131\n"}
		if got := hostWebPort(st); got != c.want {
			t.Errorf("%s: hostWebPort = %d, want %d", c.name, got, c.want)
		}
	}
}

// Naming starts as soon as the stay-up check begins, not sixty seconds later
// when the check ends: Open gets the requested name right away while the watch
// is still running.
func TestNameStreamRunsWhenWatchStarts(t *testing.T) {
	pr, pw := io.Pipe()
	s := &server{}
	named := make(chan struct{})
	out := s.nameStream(context.Background(), pr, func(ctx context.Context) string {
		close(named)
		return "[fjord] iptvnator is at https://tv.example.test\n"
	})
	defer out.Close()

	// Write bring-up + watch start, then keep the watch pipe open.
	go func() {
		_, _ = pw.Write([]byte("Starting iptvnator_1\n" + engine.WatchStartPrefix + "iptvnator stays up for 1m0s\n"))
	}()

	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 4096)
		var acc strings.Builder
		for {
			n, err := out.Read(buf)
			if n > 0 {
				acc.Write(buf[:n])
				if strings.Contains(acc.String(), "https://tv.example.test") {
					got <- acc.String()
					return
				}
			}
			if err != nil {
				got <- acc.String()
				return
			}
		}
	}()

	select {
	case <-named:
	case <-time.After(2 * time.Second):
		t.Fatal("naming did not start when WatchStartPrefix arrived")
	}
	select {
	case text := <-got:
		if !strings.Contains(text, "[fjord] iptvnator is at https://tv.example.test\n") {
			t.Fatalf("output missing name line while watch still open: %q", text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("name line was not streamed before watch ended")
	}
	_ = pw.Close()
}

// A watch failure or take-over cancels any in-progress naming retry right away
// instead of hanging until the retry budget runs out.
func TestNameStreamCancelsOnWatchErrorOrTakeover(t *testing.T) {
	for _, endLine := range []string{"[error] app stopped after install\n", engine.WatchEndedLine + "\n"} {
		pr, pw := io.Pipe()
		s := &server{}
		cancelled := make(chan struct{})
		out := s.nameStream(context.Background(), pr, func(ctx context.Context) string {
			<-ctx.Done()
			close(cancelled)
			return ""
		})
		go func() {
			_, _ = pw.Write([]byte(engine.WatchStartPrefix + "app stays up for 1m0s\n"))
			_, _ = pw.Write([]byte(endLine))
			_ = pw.Close()
		}()
		_, _ = io.ReadAll(out)
		_ = out.Close()
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatalf("endLine %q: naming context was not cancelled", endLine)
		}
	}
}

// Engines without a stay-up watch still run naming at EOF, unless an [error]
// line appeared.
func TestNameStreamFallbackOnNoWatch(t *testing.T) {
	s := &server{}
	var calls int
	out := s.nameStream(context.Background(), io.NopCloser(strings.NewReader("started\n")), func(ctx context.Context) string {
		calls++
		return "[fjord] app is at https://app.example.test\n"
	})
	b, _ := io.ReadAll(out)
	if calls != 1 || !strings.Contains(string(b), "https://app.example.test") {
		t.Fatalf("no-watch success: calls=%d out=%q", calls, string(b))
	}

	calls = 0
	out = s.nameStream(context.Background(), io.NopCloser(strings.NewReader("[error] boom\n")), func(ctx context.Context) string {
		calls++
		return "[fjord] app is at https://app.example.test\n"
	})
	_, _ = io.ReadAll(out)
	if calls != 0 {
		t.Fatalf("no-watch error: calls=%d, want 0", calls)
	}
}
