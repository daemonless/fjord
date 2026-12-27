package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/daemonless/fjord/ui"
)

// SelfHTTPSSettings stores Fjord's own HTTPS hostname published through the
// paired names provider and whether plain HTTP from non-loopback LAN peers
// is refused.
type SelfHTTPSSettings struct {
	Enabled      bool     `json:"enabled,omitempty"`
	Name         string   `json:"name,omitempty"`
	Hostname     string   `json:"hostname,omitempty"`
	HostID       string   `json:"hostId,omitempty"`
	RequireHTTPS bool     `json:"requireHttps,omitempty"`
	ProxyAddrs   []string `json:"proxyAddrs,omitempty"`
}

// selfHTTPSConfirmWindow is how long the operator has to confirm HTTPS access
// after turning RequireHTTPS on before fjordd automatically reverts to HTTP.
// Overridden in unit tests.
var (
	selfHTTPSConfirmWindow = 60 * time.Second
	selfHTTPSNowFn         = time.Now
)

type selfHTTPSState struct {
	mu                  sync.Mutex
	requireHTTPS        bool
	pendingConfirmUntil time.Time
	timer               *time.Timer
	gen                 uint64
	proxyGen            uint64
	syncing             bool
	proxyAddrsFn        func(context.Context, *provider) []string
}

type selfHTTPSStatus struct {
	Enabled             bool   `json:"enabled"`
	Name                string `json:"name"`
	Hostname            string `json:"hostname,omitempty"`
	HostID              string `json:"hostId,omitempty"`
	RequireHTTPS        bool   `json:"requireHttps"`
	PendingConfirm      bool   `json:"pendingConfirm"`
	PendingConfirmUntil string `json:"pendingConfirmUntil,omitempty"`
	SecondsRemaining    int    `json:"secondsRemaining,omitempty"`
	ProviderReady       bool   `json:"providerReady"`
	Domain              string `json:"domain,omitempty"`
	TrustName           string `json:"trustName,omitempty"`
	TrustURL            string `json:"trustUrl,omitempty"`
	CanRequire          bool   `json:"canRequire"`
	CannotRequireReason string `json:"cannotRequireReason,omitempty"`
}

func (s *server) selfHTTPSRef() string {
	return "fjord-self:" + instanceID
}

func (s *server) initSelfHTTPS() {
	st := loadSettings(s.fjordRoot)
	sh := st.SelfHTTPS
	if sh == nil || !sh.Enabled || sh.Hostname == "" {
		return
	}
	if s.hostAllow != nil {
		s.hostAllow.setDynamic(sh.Hostname)
	}
	if s.auth != nil && len(sh.ProxyAddrs) > 0 {
		s.auth.setDynamicProxies(sh.ProxyAddrs)
	}
	s.selfHTTPS.mu.Lock()
	if s.selfHTTPS.timer != nil {
		s.selfHTTPS.timer.Stop()
		s.selfHTTPS.timer = nil
	}
	s.selfHTTPS.gen++
	s.selfHTTPS.requireHTTPS = sh.RequireHTTPS
	s.selfHTTPS.pendingConfirmUntil = time.Time{}
	s.selfHTTPS.mu.Unlock()
}

func (s *server) trustedRequestOrigin(r *http.Request) string {
	if r == nil || r.Host == "" || isLocalSocket(r) {
		return ""
	}
	h := normalizeHostHeader(r.Host)
	if h == "" {
		return ""
	}
	if net.ParseIP(h) != nil && !s.isOwnOrLoopbackIP(h) {
		return ""
	}
	scheme := "http"
	if s.overTLS(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (s *server) isRequireHTTPSEnforced() bool {
	s.selfHTTPS.mu.Lock()
	defer s.selfHTTPS.mu.Unlock()
	return s.selfHTTPS.requireHTTPS
}

func (s *server) overTLS(r *http.Request) bool {
	if s.auth != nil {
		return s.auth.overTLS(r)
	}
	return r.TLS != nil
}

func isLoopbackPeer(r *http.Request) bool {
	if r == nil {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && a.Unmap().IsLoopback()
}

func (s *server) listeningPort() int {
	if s.listenAddr == "" {
		return 0
	}
	_, portStr, err := net.SplitHostPort(s.listenAddr)
	if err != nil {
		return 3567
	}
	n, err := strconv.Atoi(portStr)
	if err != nil || n <= 0 || n > 65535 {
		return 3567
	}
	return n
}

func (s *server) selfHTTPSAddressCandidates(r *http.Request, excludeHost string) []targetCandidate {
	port := s.listeningPort()
	if port <= 0 {
		port = 3567
	}
	listenHost, _, _ := net.SplitHostPort(s.listenAddr)
	listenHost = strings.Trim(listenHost, "[]")
	if ip := net.ParseIP(listenHost); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
		return []targetCandidate{{Address: ip.String(), Port: port}}
	}
	if loopbackListen(s.listenAddr) {
		return []targetCandidate{{Address: "127.0.0.1", Port: port}}
	}

	own := hostIPv4sFn()
	if pref := preferredHostIPv4(); pref != "" && slices.Contains(own, pref) && own[0] != pref {
		reordered := make([]string, 0, len(own))
		reordered = append(reordered, pref)
		for _, ip := range own {
			if ip != pref {
				reordered = append(reordered, ip)
			}
		}
		own = reordered
	}

	var originHost string
	if r != nil {
		if o := requestOrigin(r); o != "" {
			if u, err := url.Parse(o); err == nil {
				originHost = strings.Trim(u.Hostname(), "[]")
			}
		}
	}
	var raw []string
	if ip := net.ParseIP(originHost); ip != nil && !ip.IsLoopback() {
		raw = addressCandidates(originHost, own)
	} else {
		raw = addressCandidates("", own)
	}
	var out []targetCandidate
	seen := map[string]bool{}
	for _, a := range raw {
		a = strings.TrimSpace(a)
		if a == "" || (excludeHost != "" && strings.EqualFold(a, excludeHost)) || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, targetCandidate{Address: a, Port: port})
	}
	return out
}

func (s *server) resolveProviderAddrs(ctx context.Context, p *provider) []string {
	if p == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	ownHost := map[string]bool{}
	for _, ip := range hostIPv4sFn() {
		if a, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(ip), "[]")); err == nil {
			ownHost[a.Unmap().String()] = true
		}
	}
	localProvider := false
	add := func(addr string) {
		a, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(addr), "[]"))
		if err != nil {
			return
		}
		u := a.Unmap()
		norm := u.String()
		if u.IsLoopback() || ownHost[norm] {
			localProvider = true
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	for _, a := range p.stackAddrs {
		add(a)
	}
	// When the provider is a non-host-networked local stack, its container
	// addresses are already in stackAddrs (none are loopback or host LAN IPs).
	// Trust only those container addresses so host-local processes cannot spoof
	// X-Forwarded-For via loopback or the host's LAN IP.
	if !p.linked && len(out) > 0 && !localProvider {
		return out
	}
	if u, err := url.Parse(p.base); err == nil && u.Hostname() != "" {
		h := strings.Trim(u.Hostname(), "[]")
		if net.ParseIP(h) != nil {
			add(h)
		} else {
			lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			ips, lerr := lookupHostIPsFn(lctx, h)
			cancel()
			if lerr == nil {
				for _, ip := range ips {
					add(ip.String())
				}
			}
		}
	}
	if localProvider {
		for _, lo := range []string{"127.0.0.1", "::1"} {
			if !seen[lo] {
				seen[lo] = true
				out = append(out, lo)
			}
		}
	}
	return out
}

func sameAddrList(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa := append([]string(nil), a...)
	sb := append([]string(nil), b...)
	slices.Sort(sa)
	slices.Sort(sb)
	return slices.Equal(sa, sb)
}

func (s *server) syncTrustedProxies(ctx context.Context, p *provider) []string {
	s.selfHTTPS.mu.Lock()
	gen := s.selfHTTPS.proxyGen
	fn := s.selfHTTPS.proxyAddrsFn
	s.selfHTTPS.mu.Unlock()

	var addrs []string
	if fn != nil {
		addrs = fn(ctx, p)
	} else {
		addrs = s.resolveProviderAddrs(ctx, p)
	}
	if len(addrs) == 0 {
		return addrs
	}
	s.selfHTTPS.mu.Lock()
	if s.selfHTTPS.proxyGen != gen {
		s.selfHTTPS.mu.Unlock()
		return addrs
	}
	if s.auth != nil {
		s.auth.setDynamicProxies(addrs)
	}
	if s.fjordRoot != "" {
		st := loadSettings(s.fjordRoot)
		if st.SelfHTTPS != nil && st.SelfHTTPS.Enabled && !sameAddrList(st.SelfHTTPS.ProxyAddrs, addrs) {
			nextAddrs := append([]string(nil), addrs...)
			if err := updateSettings(s.fjordRoot, func(cur *savedSettings) {
				if cur.SelfHTTPS != nil && cur.SelfHTTPS.Enabled && !sameAddrList(cur.SelfHTTPS.ProxyAddrs, nextAddrs) {
					cur.SelfHTTPS.ProxyAddrs = nextAddrs
				}
			}); err != nil {
				log.Printf("[names] could not persist updated proxy addresses: %v", err)
			}
		}
	}
	s.selfHTTPS.mu.Unlock()
	return addrs
}

// syncSelfHTTPS refreshes trusted reverse-proxy addresses (persisting any
// change to settings.json) and re-points the fjord-self:<instanceID> host
// entry on the proxy if Fjord's reachable host IP or port changed.
func (s *server) syncSelfHTTPS(ctx context.Context) error {
	if s.fjordRoot == "" {
		return nil
	}
	st := loadSettings(s.fjordRoot)
	if st.SelfHTTPS == nil || !st.SelfHTTPS.Enabled || st.SelfHTTPS.Hostname == "" {
		return nil
	}
	sh := *st.SelfHTTPS

	p, err := s.findProvider(ctx)
	if err != nil || p == nil {
		return err
	}
	hosts, err := p.hosts(ctx)
	if errors.Is(err, errUntrusted) {
		if _, _, serr := p.status(ctx); serr != nil {
			return serr
		}
		hosts, err = p.hosts(ctx)
	}
	if err != nil {
		return err
	}

	ref := s.selfHTTPSRef()
	var selfHost *providerHost
	for i := range hosts {
		if hosts[i].Ref == ref {
			selfHost = &hosts[i]
			break
		}
	}
	if selfHost == nil && sh.HostID != "" {
		for i := range hosts {
			if hosts[i].ID == sh.HostID {
				selfHost = &hosts[i]
				break
			}
		}
	}
	if selfHost == nil {
		return nil
	}

	candidates := s.selfHTTPSAddressCandidates(nil, sh.Hostname)
	if len(candidates) == 0 {
		return nil
	}
	for _, c := range candidates {
		if strings.EqualFold(c.Address, selfHost.Target.Address) && c.Port == selfHost.Target.Port {
			return nil
		}
	}

	hit, pr, tried, _, err := p.probeTarget(ctx, candidates)
	if err != nil {
		return err
	}
	if !pr.Reachable {
		return fmt.Errorf("%s cannot reach fjord at %s", p.Stack, strings.Join(tried, " or "))
	}
	if strings.EqualFold(hit.Address, selfHost.Target.Address) &&
		hit.Port == selfHost.Target.Port &&
		pr.HTTPS == selfHost.Target.HTTPS &&
		pr.UntrustedCert == selfHost.Target.AcceptUntrusted {
		return nil
	}

	putIn := *selfHost
	putIn.OwnOrigin = true
	putIn.Target.Address = hit.Address
	putIn.Target.Port = hit.Port
	putIn.Target.HTTPS = pr.HTTPS
	putIn.Target.AcceptUntrusted = pr.UntrustedCert
	var updated providerHost
	if _, err := p.call(ctx, http.MethodPut, "/api/v1/hosts/"+url.PathEscape(selfHost.ID), putIn.input(), &updated); err != nil {
		return err
	}
	if updated.ID != "" && updated.ID != sh.HostID {
		_ = updateSettings(s.fjordRoot, func(cur *savedSettings) {
			if cur.SelfHTTPS != nil && cur.SelfHTTPS.Enabled {
				cur.SelfHTTPS.HostID = updated.ID
			}
		})
	}
	log.Printf("[names] fjord-self is at %s:%d now; updated %s", hit.Address, hit.Port, sh.Hostname)
	return nil
}

// triggerSelfHTTPSSync kicks off a non-blocking singleflight Self-HTTPS sync
// pass when SelfHTTPS is enabled. Called from the periodic event loop.
func (s *server) triggerSelfHTTPSSync() {
	if s.fjordRoot == "" {
		return
	}
	sh := loadSettings(s.fjordRoot).SelfHTTPS
	if sh == nil || !sh.Enabled || sh.Hostname == "" {
		return
	}
	s.selfHTTPS.mu.Lock()
	if s.selfHTTPS.syncing {
		s.selfHTTPS.mu.Unlock()
		return
	}
	s.selfHTTPS.syncing = true
	s.selfHTTPS.mu.Unlock()

	go func() {
		defer func() {
			s.selfHTTPS.mu.Lock()
			s.selfHTTPS.syncing = false
			s.selfHTTPS.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := s.syncSelfHTTPS(ctx); err != nil {
			log.Printf("[names] self-HTTPS sync: %v", err)
		}
	}()
}

// runSelfHTTPSSyncLoop periodically refreshes Self-HTTPS proxy addresses and
// target entries while SelfHTTPS is enabled, stopping cleanly on ctx cancel.
func (s *server) runSelfHTTPSSyncLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.fjordRoot == "" {
				continue
			}
			sh := loadSettings(s.fjordRoot).SelfHTTPS
			if sh == nil || !sh.Enabled || sh.Hostname == "" {
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			if err := s.syncSelfHTTPS(cctx); err != nil && ctx.Err() == nil {
				log.Printf("[names] self-HTTPS sync: %v", err)
			}
			cancel()
		}
	}
}

func (s *server) clearSelfHTTPSRuntime() {
	s.selfHTTPS.mu.Lock()
	if s.selfHTTPS.timer != nil {
		s.selfHTTPS.timer.Stop()
		s.selfHTTPS.timer = nil
	}
	s.selfHTTPS.gen++
	s.selfHTTPS.proxyGen++
	s.selfHTTPS.requireHTTPS = false
	s.selfHTTPS.pendingConfirmUntil = time.Time{}
	if s.auth != nil {
		s.auth.setDynamicProxies(nil)
	}
	s.selfHTTPS.mu.Unlock()

	if s.hostAllow != nil {
		s.hostAllow.setDynamic()
	}
}

func (s *server) clearSelfHTTPSLocal() {
	s.clearSelfHTTPSRuntime()
	if loadSettings(s.fjordRoot).SelfHTTPS == nil {
		return
	}
	if err := updateSettings(s.fjordRoot, func(st *savedSettings) {
		st.SelfHTTPS = nil
	}); err != nil {
		log.Printf("[names] could not clear self-HTTPS settings: %v", err)
	}
}

func (s *server) cleanupSelfHTTPSOnUnlink(ctx context.Context) {
	st := loadSettings(s.fjordRoot)
	if st.SelfHTTPS == nil || !st.SelfHTTPS.Enabled {
		return
	}
	p := s.linkedProvider()
	if p == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = s.removeSelfHTTPSHost(cctx, p, st.SelfHTTPS.HostID)
}

func (s *server) removeSelfHTTPSHost(ctx context.Context, p *provider, hostID string) error {
	if p == nil {
		return nil
	}
	if hostID != "" {
		code, err := p.call(ctx, http.MethodDelete, "/api/v1/hosts/"+url.PathEscape(hostID), nil, nil)
		if err == nil || code == http.StatusNotFound {
			return nil
		}
		if code != 0 && code != http.StatusBadGateway {
			return err
		}
	}
	hosts, err := p.hosts(ctx)
	if err != nil {
		return err
	}
	ref := s.selfHTTPSRef()
	for _, h := range hosts {
		if h.Ref == ref {
			code, err := p.call(ctx, http.MethodDelete, "/api/v1/hosts/"+url.PathEscape(h.ID), nil, nil)
			if err != nil && code != http.StatusNotFound {
				return err
			}
		}
	}
	return nil
}

func fjordIconBytes() []byte {
	for _, p := range []string{"dist/favicon.svg", "public/favicon.svg"} {
		if b, err := fs.ReadFile(ui.Files, p); err == nil && len(b) > 0 {
			return b
		}
	}
	return nil
}

func (s *server) canRequireHTTPS(ctx context.Context, st savedSettings) (bool, string) {
	if st.SelfHTTPS == nil || !st.SelfHTTPS.Enabled || st.SelfHTTPS.Hostname == "" {
		return false, "Publish Fjord's HTTPS address first."
	}
	if s.auth != nil {
		if s.auth.off {
			if !s.auth.hasTrustedProxies() {
				if p, _ := s.findProvider(ctx); p != nil {
					s.syncTrustedProxies(ctx, p)
				}
			}
			if !s.auth.hasTrustedProxies() {
				return false, "FJORD_AUTH=none blocks proxy requests until the reverse proxy address is trusted."
			}
		} else {
			if _, err := s.auth.store.read(); err != nil {
				return false, "Account store cannot be read."
			}
		}
	}
	return true, ""
}

func (s *server) armRequireHTTPSPendingLocked() time.Time {
	window := selfHTTPSConfirmWindow
	now := selfHTTPSNowFn()
	until := now.Add(window)
	if s.selfHTTPS.timer != nil {
		s.selfHTTPS.timer.Stop()
	}
	s.selfHTTPS.gen++
	gen := s.selfHTTPS.gen
	s.selfHTTPS.requireHTTPS = true
	s.selfHTTPS.pendingConfirmUntil = until
	s.selfHTTPS.timer = time.AfterFunc(window, func() {
		s.revertRequireHTTPSIfGen(gen, window)
	})
	return until
}

func (s *server) startRequireHTTPSPending() time.Time {
	s.selfHTTPS.mu.Lock()
	defer s.selfHTTPS.mu.Unlock()
	return s.armRequireHTTPSPendingLocked()
}

func (s *server) revertRequireHTTPSIfGen(gen uint64, window time.Duration) {
	s.selfHTTPS.mu.Lock()
	defer s.selfHTTPS.mu.Unlock()
	if s.selfHTTPS.gen != gen || s.selfHTTPS.pendingConfirmUntil.IsZero() {
		return
	}
	s.selfHTTPS.requireHTTPS = false
	s.selfHTTPS.pendingConfirmUntil = time.Time{}
	s.selfHTTPS.timer = nil
	log.Printf("[names] RequireHTTPS was not confirmed within %s; reverted to allow HTTP", window)
}

func (s *server) disableRequireHTTPS() error {
	s.selfHTTPS.mu.Lock()
	defer s.selfHTTPS.mu.Unlock()
	if s.selfHTTPS.timer != nil {
		s.selfHTTPS.timer.Stop()
		s.selfHTTPS.timer = nil
	}
	s.selfHTTPS.gen++
	s.selfHTTPS.requireHTTPS = false
	s.selfHTTPS.pendingConfirmUntil = time.Time{}

	return updateSettings(s.fjordRoot, func(st *savedSettings) {
		if st.SelfHTTPS != nil {
			st.SelfHTTPS.RequireHTTPS = false
		}
	})
}

func (s *server) confirmRequireHTTPS() error {
	s.selfHTTPS.mu.Lock()
	defer s.selfHTTPS.mu.Unlock()
	persisted := loadSettings(s.fjordRoot).SelfHTTPS
	if persisted == nil || !persisted.Enabled || persisted.Hostname == "" {
		if s.selfHTTPS.timer != nil {
			s.selfHTTPS.timer.Stop()
			s.selfHTTPS.timer = nil
		}
		s.selfHTTPS.gen++
		s.selfHTTPS.requireHTTPS = false
		s.selfHTTPS.pendingConfirmUntil = time.Time{}
		return errors.New("publish Fjord's HTTPS address first")
	}
	if s.selfHTTPS.requireHTTPS && persisted.RequireHTTPS && s.selfHTTPS.pendingConfirmUntil.IsZero() {
		return nil
	}
	now := selfHTTPSNowFn()
	if !s.selfHTTPS.requireHTTPS || s.selfHTTPS.pendingConfirmUntil.IsZero() || now.After(s.selfHTTPS.pendingConfirmUntil) {
		if s.selfHTTPS.timer != nil {
			s.selfHTTPS.timer.Stop()
			s.selfHTTPS.timer = nil
		}
		s.selfHTTPS.gen++
		s.selfHTTPS.requireHTTPS = false
		s.selfHTTPS.pendingConfirmUntil = time.Time{}
		return errors.New("confirmation window expired; turn on Require HTTPS again")
	}

	missing := false
	if err := updateSettings(s.fjordRoot, func(st *savedSettings) {
		if st.SelfHTTPS == nil || !st.SelfHTTPS.Enabled || st.SelfHTTPS.Hostname == "" {
			missing = true
			return
		}
		st.SelfHTTPS.RequireHTTPS = true
	}); err != nil {
		if s.selfHTTPS.timer != nil {
			s.selfHTTPS.timer.Stop()
			s.selfHTTPS.timer = nil
		}
		s.selfHTTPS.gen++
		s.selfHTTPS.requireHTTPS = false
		s.selfHTTPS.pendingConfirmUntil = time.Time{}
		return err
	}
	if missing {
		if s.selfHTTPS.timer != nil {
			s.selfHTTPS.timer.Stop()
			s.selfHTTPS.timer = nil
		}
		s.selfHTTPS.gen++
		s.selfHTTPS.requireHTTPS = false
		s.selfHTTPS.pendingConfirmUntil = time.Time{}
		return errors.New("publish Fjord's HTTPS address first")
	}
	if s.selfHTTPS.timer != nil {
		s.selfHTTPS.timer.Stop()
		s.selfHTTPS.timer = nil
	}
	s.selfHTTPS.gen++
	s.selfHTTPS.requireHTTPS = true
	s.selfHTTPS.pendingConfirmUntil = time.Time{}
	return nil
}

func (s *server) selfHTTPSPayload(ctx context.Context, p *provider, ps providerStatus, haveStatus bool) selfHTTPSStatus {
	st := loadSettings(s.fjordRoot)
	sh := st.SelfHTTPS
	out := selfHTTPSStatus{Name: "fjord"}
	if sh != nil {
		out.Enabled = sh.Enabled
		if sh.Name != "" {
			out.Name = sh.Name
		}
		out.Hostname = sh.Hostname
		out.HostID = sh.HostID
	}

	s.selfHTTPS.mu.Lock()
	out.RequireHTTPS = s.selfHTTPS.requireHTTPS
	until := s.selfHTTPS.pendingConfirmUntil
	if out.RequireHTTPS && !until.IsZero() {
		rem := until.Sub(selfHTTPSNowFn())
		if rem > 0 {
			out.PendingConfirm = true
			out.PendingConfirmUntil = until.UTC().Format(time.RFC3339)
			out.SecondsRemaining = max(1, int((rem+time.Second-1)/time.Second))
		}
	}
	s.selfHTTPS.mu.Unlock()

	if haveStatus {
		out.ProviderReady = ps.Setup.Complete && ps.Domain != ""
		out.Domain = ps.Domain
		out.TrustName = ps.ProxyName
		out.TrustURL = ps.TrustURL
	} else if p != nil {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		st2, _, err := p.status(pctx)
		cancel()
		if err == nil {
			out.ProviderReady = st2.Setup.Complete && st2.Domain != ""
			out.Domain = st2.Domain
			out.TrustName = st2.ProxyName
			out.TrustURL = st2.TrustURL
		}
	}

	canReq, reason := s.canRequireHTTPS(ctx, st)
	out.CanRequire = canReq
	out.CannotRequireReason = reason
	return out
}

func (s *server) handleSelfHTTPS(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		p, _ := s.findProvider(ctx)
		writeJSONValue(w, s.selfHTTPSPayload(ctx, p, providerStatus{}, false))

	case http.MethodPost:
		var req struct {
			Name string `json:"name"`
		}
		if r.ContentLength != 0 {
			if err := decodeNonNullJSON(r.Body, &req); err != nil {
				http.Error(w, "invalid JSON payload", http.StatusBadRequest)
				return
			}
		}
		label := "fjord"
		if strings.TrimSpace(req.Name) != "" {
			label = nameLabel(req.Name)
			if label == "" || len(label) > 40 {
				http.Error(w, "give it a short name (letters, digits, and dashes)", http.StatusBadRequest)
				return
			}
		}

		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		p, err := s.findProvider(ctx)
		if err != nil || p == nil {
			http.Error(w, cmpErr(err, "connect a reverse proxy first"), http.StatusConflict)
			return
		}
		ps, _, err := p.status(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if !ps.Setup.Complete || ps.Domain == "" {
			http.Error(w, "finish setting up the reverse proxy first", http.StatusConflict)
			return
		}
		proxyAddrs := s.syncTrustedProxies(ctx, p)

		cur := loadSettings(s.fjordRoot).SelfHTTPS
		excludeHost := ""
		if cur != nil {
			excludeHost = cur.Hostname
		}
		candidates := s.selfHTTPSAddressCandidates(r, excludeHost)
		hit, pr, tried, code, err := p.probeTarget(ctx, candidates)
		if err != nil {
			if code == 0 {
				code = http.StatusBadGateway
			}
			http.Error(w, err.Error(), code)
			return
		}
		if !pr.Reachable {
			http.Error(w, fmt.Sprintf("%s cannot reach fjord at %s", p.Stack, strings.Join(tried, " or ")), http.StatusConflict)
			return
		}

		body := map[string]any{
			"name": label,
			"target": map[string]any{
				"address":         hit.Address,
				"port":            hit.Port,
				"https":           pr.HTTPS,
				"acceptUntrusted": pr.UntrustedCert,
			},
			"access":    "home",
			"ref":       s.selfHTTPSRef(),
			"ownOrigin": true,
		}

		var existingID string
		if cur != nil && cur.HostID != "" {
			existingID = cur.HostID
		} else if hosts, herr := p.hosts(ctx); herr == nil {
			ref := s.selfHTTPSRef()
			for _, h := range hosts {
				if h.Ref == ref {
					existingID = h.ID
					break
				}
			}
		}

		var h providerHost
		var callCode int
		if existingID != "" {
			var putIn providerHost
			putIn.Name = label
			putIn.Access = "home"
			putIn.Ref = s.selfHTTPSRef()
			putIn.OwnOrigin = true
			putIn.Target.Address = hit.Address
			putIn.Target.Port = hit.Port
			putIn.Target.HTTPS = pr.HTTPS
			putIn.Target.AcceptUntrusted = pr.UntrustedCert
			callCode, err = p.call(ctx, http.MethodPut, "/api/v1/hosts/"+url.PathEscape(existingID), putIn.input(), &h)
			if err != nil && callCode == http.StatusNotFound {
				existingID = ""
			}
		}
		if existingID == "" {
			callCode, err = p.call(ctx, http.MethodPost, "/api/v1/hosts", body, &h)
		}
		if err != nil {
			status := http.StatusBadGateway
			if callCode == http.StatusConflict || callCode == http.StatusBadRequest {
				status = callCode
			}
			http.Error(w, err.Error(), status)
			return
		}

		if icon := fjordIconBytes(); len(icon) > 0 {
			p.sendIconBytes(ctx, &h, icon)
		}

		hostname := label + "." + ps.Domain
		if u, uerr := url.Parse(h.URL); uerr == nil && u.Hostname() != "" {
			hostname = u.Hostname()
		}
		if h.Name != "" {
			label = h.Name
		}

		s.selfHTTPS.mu.Lock()
		err = updateSettings(s.fjordRoot, func(st *savedSettings) {
			fresh := st.SelfHTTPS
			keepRequire := fresh != nil && fresh.RequireHTTPS && strings.EqualFold(fresh.Hostname, hostname)
			if !keepRequire {
				if s.selfHTTPS.timer != nil {
					s.selfHTTPS.timer.Stop()
					s.selfHTTPS.timer = nil
				}
				s.selfHTTPS.gen++
				s.selfHTTPS.requireHTTPS = false
				s.selfHTTPS.pendingConfirmUntil = time.Time{}
			}
			savedAddrs := proxyAddrs
			if len(savedAddrs) == 0 && fresh != nil && len(fresh.ProxyAddrs) > 0 {
				savedAddrs = fresh.ProxyAddrs
			}
			st.SelfHTTPS = &SelfHTTPSSettings{
				Enabled:      true,
				Name:         label,
				Hostname:     hostname,
				HostID:       h.ID,
				RequireHTTPS: keepRequire,
				ProxyAddrs:   savedAddrs,
			}
		})
		s.selfHTTPS.mu.Unlock()
		if err != nil {
			http.Error(w, "persist: "+err.Error(), http.StatusInternalServerError)
			return
		}

		if s.hostAllow != nil {
			s.hostAllow.setDynamic(hostname)
		}
		s.sayHello(ctx, p, s.instance())
		writeJSONValue(w, s.selfHTTPSPayload(ctx, p, ps, true))

	case http.MethodDelete:
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		cur := loadSettings(s.fjordRoot).SelfHTTPS
		if err := s.disableRequireHTTPS(); err != nil {
			http.Error(w, "persist: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if p, err := s.findProvider(ctx); err == nil && p != nil {
			hostID := ""
			if cur != nil {
				hostID = cur.HostID
			}
			_ = s.removeSelfHTTPSHost(ctx, p, hostID)
		}
		s.selfHTTPS.mu.Lock()
		if s.selfHTTPS.timer != nil {
			s.selfHTTPS.timer.Stop()
			s.selfHTTPS.timer = nil
		}
		s.selfHTTPS.gen++
		s.selfHTTPS.requireHTTPS = false
		s.selfHTTPS.pendingConfirmUntil = time.Time{}
		err := updateSettings(s.fjordRoot, func(st *savedSettings) {
			st.SelfHTTPS = nil
		})
		s.selfHTTPS.mu.Unlock()
		if err != nil {
			http.Error(w, "persist: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if s.hostAllow != nil {
			s.hostAllow.setDynamic()
		}
		p, _ := s.findProvider(ctx)
		writeJSONValue(w, s.selfHTTPSPayload(ctx, p, providerStatus{}, false))

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *server) handleSelfHTTPSRequire(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Require bool `json:"require"`
	}
	if err := decodeNonNullJSON(r.Body, &req); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !req.Require {
		if err := s.disableRequireHTTPS(); err != nil {
			http.Error(w, "persist: "+err.Error(), http.StatusInternalServerError)
			return
		}
		p, _ := s.findProvider(ctx)
		writeJSONValue(w, s.selfHTTPSPayload(ctx, p, providerStatus{}, false))
		return
	}

	st := loadSettings(s.fjordRoot)
	if ok, reason := s.canRequireHTTPS(ctx, st); !ok {
		http.Error(w, reason, http.StatusConflict)
		return
	}
	s.selfHTTPS.mu.Lock()
	cur := loadSettings(s.fjordRoot).SelfHTTPS
	if cur == nil || !cur.Enabled || cur.Hostname == "" {
		s.selfHTTPS.mu.Unlock()
		http.Error(w, "Publish Fjord's HTTPS address first.", http.StatusConflict)
		return
	}
	if cur.RequireHTTPS {
		if s.selfHTTPS.timer != nil {
			s.selfHTTPS.timer.Stop()
			s.selfHTTPS.timer = nil
		}
		s.selfHTTPS.gen++
		s.selfHTTPS.requireHTTPS = true
		s.selfHTTPS.pendingConfirmUntil = time.Time{}
		s.selfHTTPS.mu.Unlock()
		p, _ := s.findProvider(ctx)
		writeJSONValue(w, s.selfHTTPSPayload(ctx, p, providerStatus{}, false))
		return
	}
	s.armRequireHTTPSPendingLocked()
	s.selfHTTPS.mu.Unlock()

	p, _ := s.findProvider(ctx)
	writeJSONValue(w, s.selfHTTPSPayload(ctx, p, providerStatus{}, false))
}

func (s *server) handleSelfHTTPSConfirm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.overTLS(r) {
		hostname := ""
		if sh := loadSettings(s.fjordRoot).SelfHTTPS; sh != nil {
			hostname = sh.Hostname
		}
		msg := "open the HTTPS address to confirm HTTPS access"
		if hostname != "" {
			msg = "open https://" + hostname + " to confirm HTTPS access"
		}
		http.Error(w, msg, http.StatusForbidden)
		return
	}
	if err := s.confirmRequireHTTPS(); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	p, _ := s.findProvider(ctx)
	writeJSONValue(w, s.selfHTTPSPayload(ctx, p, providerStatus{}, false))
}

func (s *server) currentOrigin() string {
	s.helloMu.Lock()
	defer s.helloMu.Unlock()
	return s.origin
}

func (s *server) isOwnOrLoopbackIP(host string) bool {
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false
	}
	u := a.Unmap()
	if u.IsLoopback() {
		return true
	}
	norm := u.String()
	for _, ip := range hostIPv4sFn() {
		if oa, oerr := netip.ParseAddr(strings.Trim(strings.TrimSpace(ip), "[]")); oerr == nil && oa.Unmap().String() == norm {
			return true
		}
	}
	return false
}

func (s *server) pingOriginAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return false
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	port := u.Port()
	if sh := loadSettings(s.fjordRoot).SelfHTTPS; sh != nil && sh.Enabled && sh.Hostname != "" {
		if strings.EqualFold(u.Scheme, "https") && strings.EqualFold(u.Hostname(), sh.Hostname) && (port == "" || port == "443") {
			return true
		}
	}
	if cur := s.currentOrigin(); cur != "" && strings.EqualFold(raw, cur) {
		return true
	}
	h := normalizeHostHeader(u.Host)
	namedAllowed := false
	if net.ParseIP(h) != nil {
		namedAllowed = s.isOwnOrLoopbackIP(h)
	} else if s.hostAllow != nil {
		namedAllowed = s.hostAllow.allows(u.Host)
	}
	if namedAllowed {
		lp := s.listeningPort()
		if lp == 0 {
			return true
		}
		if u.Scheme == "https" && (port == "" || port == "443") {
			return true
		}
		if port == strconv.Itoa(lp) {
			return true
		}
	}
	return false
}

func (s *server) handlePing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Add("Vary", "Origin")
	if origin := r.Header.Get("Origin"); origin != "" && s.pingOriginAllowed(origin) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Max-Age", "300")
	}
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		writeJSONValue(w, map[string]any{"ok": true, "https": s.overTLS(r)})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *server) allowHTTPCommand() string {
	if s != nil && s.stacksDir != "" && s.stacksDir != defaultStacksDir {
		return "fjord allow-http --stacks-dir " + s.stacksDir
	}
	return "fjord allow-http"
}

func (s *server) requireHTTPS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.selfHTTPS.mu.Lock()
		enforced := s.selfHTTPS.requireHTTPS
		pending := !s.selfHTTPS.pendingConfirmUntil.IsZero()
		s.selfHTTPS.mu.Unlock()
		if !enforced {
			next.ServeHTTP(w, r)
			return
		}
		if isLocalSocket(r) || isLoopbackPeer(r) || s.overTLS(r) || r.URL.Path == "/healthz" || r.URL.Path == "/api/ping" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		hostname := ""
		if sh := loadSettings(s.fjordRoot).SelfHTTPS; sh != nil {
			hostname = sh.Hostname
		}
		targetURL := ""
		if hostname != "" {
			targetURL = "https://" + hostname
			if pending {
				targetURL += "/#/settings/names"
			}
		}
		allowCmd := s.allowHTTPCommand()
		msg := fmt.Sprintf("HTTPS is required on this host. To allow plain HTTP again from the host, run: %s", allowCmd)
		if targetURL != "" {
			msg = fmt.Sprintf("HTTPS is required on this host. Open %s instead. To allow plain HTTP again from the host, run: %s", targetURL, allowCmd)
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/catalog/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]string{"error": msg})
			return
		}
		if strings.Contains(r.Header.Get("Accept"), "text/html") && targetURL != "" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			esc := html.EscapeString(targetURL)
			escCmd := html.EscapeString(allowCmd)
			fmt.Fprintf(w, "<!doctype html><meta charset=\"utf-8\"><title>HTTPS required</title>"+
				"<p>HTTPS is required on this host. Open <a href=\"%s\">%s</a> instead.</p>"+
				"<p>To allow plain HTTP again from the host, run: <code>%s</code></p>", esc, esc, escCmd)
			return
		}
		http.Error(w, msg, http.StatusForbidden)
	})
}
