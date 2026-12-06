package main

import (
	"context"
	"io"
	"log"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
)

// name_env (x-fjord): variables an app takes its names in. Some apps refuse
// a name nobody told them (SABnzbd answers "Hostname verification failed"
// behind the proxy) or need their own address (a base URL). When a names
// provider gives a stack a name, or changes or takes it away, fjord fills
// these from templates -- {name} is the main name, {names} every name,
// comma-separated, {proxy} where the provider connects from (an app that
// trusts only its proxy: Home Assistant's trusted_proxies) -- and recreates
// the app so it reads them. fjord knows nothing about the apps: the hint and
// what the variable means are theirs.

// nameEnvHints is the stack's x-fjord.name_env; for a stack whose compose
// predates the hint (installed or adopted earlier), its catalog app's.
func (s *server) nameEnvHints(ctx context.Context, st *stack.Stack) map[string]string {
	var x struct {
		XFjord struct {
			NameEnv map[string]string `yaml:"name_env"`
		} `yaml:"x-fjord"`
	}
	if yaml.Unmarshal([]byte(st.Compose), &x) == nil && len(x.XFjord.NameEnv) > 0 {
		return validNameEnv(x.XFjord.NameEnv)
	}
	if st.State == nil || st.State.Origin.AppID == "" || s.cat == nil {
		return nil
	}
	raw, err := s.originManifest(ctx, st)
	if err != nil {
		return nil
	}
	m, err := manifest.Parse(string(raw))
	if err != nil {
		return nil
	}
	return validNameEnv(m.NameEnv)
}

func validNameEnv(in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		if manifest.EnvName(k) {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// stackNames are the full names the provider gives a stack (any of its
// services), main names first, in a stable order.
func stackNames(hosts []providerHost, stackName string) []string {
	var main, extra []string
	for _, h := range hosts {
		key, ok := ownKey(h.Ref)
		if !ok {
			continue
		}
		if st, _, _ := strings.Cut(key, "/"); st != stackName {
			continue
		}
		u, err := url.Parse(h.URL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		full := u.Hostname()
		if !validHostname(full) {
			continue
		}
		main = append(main, full)
		// Extra names are labels under the same ending.
		if domain, ok := strings.CutPrefix(full, h.Name+"."); ok {
			for _, e := range h.ExtraNames {
				cand := e + "." + domain
				if e != "" && !strings.Contains(e, ".") && validHostname(cand) {
					extra = append(extra, cand)
				}
			}
		}
	}
	slices.Sort(main)
	slices.Sort(extra)
	return slices.Compact(append(main, extra...))
}

// fillNameEnv turns the templates into values for these names and the
// provider's sources.
func fillNameEnv(hints map[string]string, names, proxies []string) map[string]string {
	first := ""
	if len(names) > 0 {
		first = names[0]
	}
	out := map[string]string{}
	for k, tmpl := range hints {
		v := strings.ReplaceAll(tmpl, "{names}", strings.Join(names, ","))
		v = strings.ReplaceAll(v, "{proxy}", strings.Join(proxies, ","))
		out[k] = strings.ReplaceAll(v, "{name}", first)
	}
	return out
}

func wantsProxy(hints map[string]string) bool {
	for _, t := range hints {
		if strings.Contains(t, "{proxy}") {
			return true
		}
	}
	return false
}

// proxySources are where the provider's requests come from, as an app sees
// them. One on this host: the subnet holding each of its addresses, since its
// address changes when it is recreated and its network does not (the engine's
// networks, and every defined one: a stack's default bridge is only among
// the latter); an address in no known subnet is itself. A linked one: its
// host, which is what its traffic leaves from.
func (s *server) proxySources(ctx context.Context, p *provider) []string {
	if p.linked {
		u, err := url.Parse(p.base)
		if err != nil || u.Hostname() == "" {
			return nil
		}
		if ip := net.ParseIP(u.Hostname()); ip != nil {
			return []string{ip.String()}
		}
		addrs, _ := net.DefaultResolver.LookupHost(ctx, u.Hostname())
		slices.Sort(addrs)
		return addrs
	}
	st, err := s.manager.Get(p.Stack)
	if err != nil {
		return nil
	}
	be := s.backendFor(st)
	status, err := be.Status(ctx, st)
	if err != nil {
		return nil
	}
	var subnets []string
	if nets, err := be.Networks(ctx); err == nil {
		for _, n := range nets {
			subnets = append(subnets, n.Subnet)
		}
	}
	for _, n := range hostnet.List() {
		subnets = append(subnets, n.Subnet)
	}
	var out []string
	for _, v := range stackServices(st, status) {
		addrs := slices.Collect(maps.Values(v.Live))
		if len(addrs) == 0 {
			addrs = []string{v.Address}
		}
		for _, a := range addrs {
			if a != "" {
				out = append(out, subnetOf(a, subnets))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// subnetOf is the first of subnets holding addr, or addr when none does.
func subnetOf(addr string, subnets []string) string {
	ip := net.ParseIP(addr)
	for _, sub := range subnets {
		if _, n, err := net.ParseCIDR(sub); err == nil && ip != nil && n.Contains(ip) {
			return n.String()
		}
	}
	return addr
}

// validHostname checks that s is a clean DNS hostname with no control chars,
// whitespace, or non-DNS punctuation.
func validHostname(s string) bool {
	if s == "" || len(s) > 253 || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// cleanEnvToken strips control characters (including \r, \n, \x00) so an
// untrusted value cannot inject new lines into .env.
func cleanEnvToken(s string) (string, bool) {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	return s, true
}

// setEnvValues sets KEY=VALUE lines in .env text, replacing a key's line
// where it has one; reports whether anything changed. Keys or values with
// control characters are ignored so no caller can inject lines into .env.
func setEnvValues(env string, vals map[string]string) (string, bool) {
	safe := make(map[string]string, len(vals))
	for k, v := range vals {
		k = strings.TrimSpace(k)
		if !manifest.EnvName(k) {
			continue
		}
		if cv, ok := cleanEnvToken(v); ok {
			safe[k] = cv
		}
	}
	vals = safe
	lines := strings.Split(strings.TrimRight(env, "\n"), "\n")
	if env == "" {
		lines = nil
	}
	seen := map[string]bool{}
	changed := false
	for i, line := range lines {
		k, old, ok := strings.Cut(strings.TrimSpace(line), "=")
		v, want := vals[strings.TrimSpace(k)]
		if !ok || !want {
			continue
		}
		seen[strings.TrimSpace(k)] = true
		if strings.TrimSpace(old) != v {
			lines[i] = strings.TrimSpace(k) + "=" + v
			changed = true
		}
	}
	for _, k := range slices.Sorted(maps.Keys(vals)) {
		if !seen[k] {
			lines = append(lines, k+"="+vals[k])
			changed = true
		}
	}
	return strings.Join(lines, "\n") + "\n", changed
}

// applyNameEnvLater runs applyNameEnv in the background: naming has already
// succeeded, and the app's recreate is not the caller's to wait for.
func (s *server) applyNameEnvLater(stackKey string) {
	stackName, _, _ := strings.Cut(stackKey, "/")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := s.applyNameEnv(ctx, stackName); err != nil {
			log.Printf("[names] %s: name_env: %v", stackName, err)
		}
	}()
}

func lockStackForNameEnv(ctx context.Context, stackName string) (func(), bool) {
	for {
		if unlock, ok := lockStackAs(stackName, "up"); ok {
			return unlock, true
		}
		if stopping.Load() {
			return func() {}, false
		}
		// Keep waiting when op is nil too: lockStackAs deletes busyOps before
		// publishing the post-action snapshot and releasing the mutex.
		if op := loadBusy(stackName); op != nil && op.action != "installing" {
			return func() {}, false
		}
		t := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return func() {}, false
		case <-t.C:
		}
	}
}

// applyNameEnv fills a stack's name_env from the names it has now, passes
// the variables to its service, and recreates it when it runs. During an
// install, it waits until the bring-up can hand over its lock so the new name
// variables are applied instead of stranded as pending changes.
func (s *server) applyNameEnv(ctx context.Context, stackName string) error {
	st, err := s.manager.Get(stackName)
	if err != nil {
		return err
	}
	hints := s.nameEnvHints(ctx, st)
	if hints == nil {
		return nil
	}
	if _, can := s.backendFor(st).(engine.Recreator); !can || strings.TrimSpace(st.Director) != "" {
		return nil
	}
	p, err := s.findProvider(ctx)
	if err != nil || p == nil {
		return err
	}
	hosts, err := p.hosts(ctx)
	if err != nil {
		return err
	}
	var proxies []string
	if wantsProxy(hints) {
		proxies = s.proxySources(ctx, p)
	}
	vals := fillNameEnv(hints, stackNames(hosts, stackName), proxies)

	unlock, ok := lockStackForNameEnv(ctx, stackName)
	defer unlock()

	keys := slices.Sorted(maps.Keys(vals))
	var oldCompose, oldEnv string
	var didChange bool
	st, err = s.manager.Update(stackName, func(cur *stack.Stack) error {
		env, changed := setEnvValues(cur.Env, vals)
		compose, cerr := composepkg.PassEnv(cur.Compose, composepkg.FirstService, keys)
		if cerr != nil {
			return cerr
		}
		if !changed && compose == cur.Compose {
			return nil
		}
		oldCompose, oldEnv = cur.Compose, cur.Env
		cur.Compose, cur.Env = compose, env
		didChange = true
		return nil
	})
	if err != nil {
		return err
	}
	if !didChange {
		return nil
	}
	log.Printf("[names] %s: set %s", stackName, strings.Join(keys, ", "))
	pending := composepkg.ChangedServices(oldCompose, envMap(oldEnv), st.Compose, st.EnvMap())
	s.recordPending(stackName, pending)
	// The mark after the record: the recreate below applies this change,
	// and only what was recorded before the mark leaves the pending list.
	// Taken first, the change stayed "pending" and the stack page asked to
	// apply what the recreate had just applied.
	read := s.pending.now()
	if !ok || len(pending) == 0 || st.State == nil || st.State.DesiredState != "running" {
		return nil
	}
	rec, can := s.backendFor(st).(engine.Recreator)
	if !can {
		return nil
	}
	note := newNote(history.Apply, history.ByAutomatic, pending...)
	note.detail = "its names changed"
	stream, err := rec.Recreate(watchable(ctx, stackName), st, pending)
	if err != nil {
		s.writeHistory(stackName, note, true, err.Error())
		return err
	}
	stream = s.clearPendingAfter(stackName, pending, read, stream)
	kept := outputs.current(stackName, "up")
	watch := &errorWatch{}
	io.Copy(io.MultiWriter(watch, kept), stream)
	stream.Close()
	kept.finish()
	s.writeHistory(stackName, note, watch.seen, watch.Message())
	log.Printf("[names] %s: recreated with its names", stackName)
	return nil
}
