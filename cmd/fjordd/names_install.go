package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/stack"

	"gopkg.in/yaml.v3"
)

// A name asked for at install is fjordd's to give, after the stack is up.
// The page used to send the request itself once the install's stream
// ended, so it was given only while that page was still open: close the
// tab or move on to the next install and the app came up with no name and
// nothing saying so. Now the request carries the name, the daemon gives it
// after the stay-up check, and the install's Output says what came of it,
// where it stays for any page opened later.

// nameAfter streams out and gives the stack the name asked for as soon as
// the stay-up check begins (containers are already up and keepAfter has
// pinned their addresses), or at EOF when there is no stay-up check. Running
// alongside the watch rather than after it means Open gets the requested name
// in seconds instead of waiting a full minute while the stack already reads
// as Running, and a watch failure or take-over cancels any pending retry.
func (s *server) nameAfter(ctx context.Context, st *stack.Stack, label, origin string, out io.ReadCloser) io.ReadCloser {
	if strings.TrimSpace(label) == "" {
		return out
	}
	var named atomic.Bool
	return s.nameStreamWithAfter(ctx, out, func(nctx context.Context) string {
		line, ok := s.giveNameAtInstall(nctx, st, label, origin)
		if ok {
			named.Store(true)
		}
		return line
	}, func() {
		if named.Load() {
			s.applyNameEnvLater(st.Name)
		}
	})
}

func (s *server) nameStream(ctx context.Context, out io.ReadCloser, give func(context.Context) string) io.ReadCloser {
	return s.nameStreamWithAfter(ctx, out, give, nil)
}

func (s *server) nameStreamWithAfter(ctx context.Context, out io.ReadCloser, give func(context.Context) string, afterGive func()) io.ReadCloser {
	pr, pw := io.Pipe()
	nameCtx, cancelName := context.WithCancel(ctx)
	go func() {
		defer cancelName()
		var (
			wmu      sync.Mutex
			wg       sync.WaitGroup
			started  bool
			errWatch errorWatch
			ended    bool
		)
		write := func(b []byte) {
			if len(b) == 0 {
				return
			}
			wmu.Lock()
			_, _ = pw.Write(b)
			wmu.Unlock()
		}
		startNaming := func() {
			started = true
			wg.Add(1)
			go func() {
				line := give(nameCtx)
				write([]byte(line))
				wg.Done()
				if afterGive != nil {
					afterGive()
				}
			}()
		}
		check := &lineWatch{prefix: engine.WatchStartPrefix, seen: startNaming}
		endedWatch := &lineWatch{prefix: engine.WatchEndedLine, seen: func() { ended = true }}
		buf := make([]byte, 4096)
		for {
			n, err := out.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				write(chunk)
				_, _ = errWatch.Write(chunk)
				_, _ = endedWatch.Write(chunk)
				_, _ = check.Write(chunk)
				if started && (errWatch.seen || ended) {
					cancelName()
				}
			}
			if err != nil {
				break
			}
		}
		if started {
			if errWatch.seen || ended {
				cancelName()
			}
			wg.Wait()
		} else if !errWatch.seen {
			write([]byte(give(ctx)))
			if afterGive != nil {
				afterGive()
			}
		}
		_ = pw.Close()
	}()
	return &cancelReadCloser{r: pr, close: func() error {
		cancelName()
		err1 := pr.Close()
		err2 := out.Close()
		if err1 != nil {
			return err1
		}
		return err2
	}}
}

type cancelReadCloser struct {
	r     io.Reader
	close func() error
}

func (c *cancelReadCloser) Read(p []byte) (int, error) { return c.r.Read(p) }
func (c *cancelReadCloser) Close() error               { return c.close() }

func (s *server) publishNames() {
	if s.events != nil {
		s.events.publish([]byte(`{"type":"names"}`))
	}
}

// namedFrom is the stack a name is given for: cur, read back for an address
// keepAfter pinned, unless a Save during the stay-up check left edits not
// applied yet. Those are not running: a new WEB_PORT saved then had the
// provider retry a port nothing answers on, under the stack's lock.
func namedFrom(installed, cur *stack.Stack) *stack.Stack {
	if cur.State != nil && len(cur.State.PendingServices) > 0 {
		return installed
	}
	return cur
}

// giveNameNow gives one stack the name asked for at install and returns the
// Output line about it. The stack is read back first: keepAfter may have
// pinned an address into its compose by now, and the engine's status says
// whether it is running at all. A stack that is not running gets no name,
// the Output already says why not.
func (s *server) giveNameNow(ctx context.Context, st *stack.Stack, label, origin string) string {
	line, ok := s.giveNameAtInstall(ctx, st, label, origin)
	if ok {
		s.applyNameEnvLater(st.Name)
	}
	return line
}

func (s *server) giveNameAtInstall(ctx context.Context, st *stack.Stack, label, origin string) (string, bool) {
	p, err := s.findProvider(ctx)
	if err != nil || p == nil {
		return noNameLine(st, cmpErr(err, "nothing installed gives names")), false
	}
	if cur, err := s.manager.Get(st.Name); err == nil {
		st = namedFrom(st, cur)
	}
	status, err := s.backendFor(st).Status(ctx, st)
	if err != nil {
		return noNameLine(st, "could not read its status: "+err.Error()), false
	}
	if status.State != "running" && status.State != "partial" {
		return noNameLine(st, "it is not running"), false
	}
	n, ok := installNameRequest(st, status, label, origin, ownAddress)
	if !ok {
		return noNameLine(st, "it has no page to open"), false
	}
	n.ownOrigin = wantsOwnOrigin(st)
	n.icon = stackIcon(st)
	domain := ""
	if ps, _, err := p.status(ctx); err == nil {
		domain = ps.Domain
	}
	res := giveName(ctx, p, n, func(d time.Duration) {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	})
	if res.Host == nil {
		if ctx.Err() != nil {
			return "", false
		}
		return noNameLine(st, cmpErr(nil, res.Error)), false
	}
	s.publishNames()
	if domain != "" {
		return fmt.Sprintf("[fjord] %s is at https://%s.%s\n", displayName(st), res.Host.Name, domain), true
	}
	return fmt.Sprintf("[fjord] %s is at %s\n", displayName(st), res.Host.Name), true
}

var giveNameRetryDelays = []time.Duration{
	2 * time.Second,
	3 * time.Second,
	5 * time.Second,
	10 * time.Second,
	10 * time.Second,
}

// giveName asks the provider, again while it cannot reach the app yet: a page
// can take a few seconds after the container starts to bind its port. Any
// other refusal (a taken name, a provider that is not set up) is final.
func giveName(ctx context.Context, p *provider, n nameRequest, sleep func(time.Duration)) nameResult {
	var res nameResult
	for try := 0; try <= len(giveNameRetryDelays); try++ {
		if try > 0 {
			if ctx.Err() != nil {
				return res
			}
			sleep(giveNameRetryDelays[try-1])
			if ctx.Err() != nil {
				return res
			}
		}
		res = p.name(ctx, n)
		if res.Host != nil || !strings.Contains(res.Error, "cannot reach") {
			return res
		}
	}
	return res
}

// installNameRequest is the name request for a stack just installed, by the
// same rule as Open: the app's own address and the port it listens on
// there when it has an address on a reachable network, else this host (the
// address the browser reached fjord at) and the port its page is published
// on. ok is false for a stack with no page.
func installNameRequest(st *stack.Stack, status engine.StackStatus, label, origin string, reachable func(string) bool) (nameRequest, bool) {
	n := nameRequest{Stack: st.Name, Label: label, HTTPS: webHTTPS(st)}
	views := stackServices(st, status)
	if addr := linkHost(views, reachable); addr != "" {
		port := containerWebPort(st)
		if port == 0 {
			return n, false
		}
		n.Address, n.Port = addr, port
		return n, true
	}
	port := hostWebPort(st)
	if port == 0 {
		return n, false
	}
	n.Address, n.Port = originHost(origin), port
	n.fallbacks = directorFallbacks(st, views, "")
	return n, true
}

// containerWebPort is the port the app's page answers on inside its
// container: the container side of the published (or stashed) mapping
// whose host side is x-fjord.web_port; 0 when there is no such mapping.
func containerWebPort(st *stack.Stack) int {
	web := webPortHint(st)
	if web == 0 {
		return 0
	}
	for _, svc := range composepkg.ParseServices(st.Compose, st.EnvMap()) {
		for _, m := range append(append([]composepkg.PortMap{}, svc.Ports...), svc.Stashed...) {
			if m.Host == web && m.Container > 0 {
				return m.Container
			}
		}
	}
	return 0
}

// hostWebPort is the port the stack's page answers on at this host's
// address: where it is published (x-fjord.web_port), or, for a service on
// the host's own network, which publishes nothing, the app's own port.
func hostWebPort(st *stack.Stack) int {
	web := webPortHint(st)
	if web == 0 {
		return 0
	}
	for _, svc := range composepkg.ParseServices(st.Compose, st.EnvMap()) {
		if !svc.NetworkHost {
			continue
		}
		for _, m := range svc.Stashed {
			if m.Host == web && m.Container > 0 {
				return m.Container
			}
		}
	}
	return web
}

// webHTTPS is the stack's x-fjord web_https: its page speaks HTTPS itself.
func webHTTPS(st *stack.Stack) bool {
	var x struct {
		XFjord struct {
			WebHTTPS bool `yaml:"web_https"`
		} `yaml:"x-fjord"`
	}
	return yaml.Unmarshal([]byte(st.Compose), &x) == nil && x.XFjord.WebHTTPS
}

// originHost is the host part of the address a browser reached fjord at,
// "" when unknown (the provider is then tried on this host's addresses).
func originHost(origin string) string {
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func noNameLine(st *stack.Stack, why string) string {
	return fmt.Sprintf("[fjord] %s has no name yet: %s. Give it one from the menu beside Open.\n", displayName(st), why)
}

// displayName is what the person called the stack, else its id.
func displayName(st *stack.Stack) string {
	if st.State != nil && strings.TrimSpace(st.State.DisplayName) != "" {
		return st.State.DisplayName
	}
	return st.Name
}
