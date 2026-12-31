package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"

	"gopkg.in/yaml.v3"
)

// A names provider is an app installed from a catalog that gives the other
// apps names (radarr.apps.lan): a reverse proxy, or anything else that
// serves the names API (docs/names-provider.md). Its manifest says how
// fjord reaches it (x-fjord.provides.names): the container port of its
// HTTPS API and the variable holding the key fjord made at install. fjord
// talks to it the way any script would, over HTTPS with that key as a
// bearer token; the provider's own root certificate is pinned once its
// setup is done (see providerPin). Nothing here knows which app it is.

// provider is a paired names provider: where its API is and how to sign the calls.
type provider struct {
	Stack      string // the stack that provides names, or a label for a linked provider
	base       string // https://<address>:<port>
	key        string
	setupToken string
	pinPath    string
	pin        *providerPin // nil until the provider is set up and its root is known
	linked     bool         // linked by hand (Settings, Names), not a stack here
	stackAddrs []string     // resolved runtime addresses of an installed provider stack
	// publicRoots verify a provider with public certificates: nil is the
	// system's. Tests set their own.
	publicRoots *x509.CertPool
}

// providerPin is what fjord trusts about a provider, kept in fjord's
// root-only secrets folder. Until the provider's setup is done it serves a
// throwaway certificate, so the first calls cannot be verified; once it
// reports its ending, fjord takes its root certificate (the one every
// device is asked to trust) and checks every later connection against it.
// A provider with public certificates has no root of its own: Root is empty
// and the system roots apply. TrustName is what the certificate is for
// (proxy.<ending>), sent as the server name since fjord dials by address.
type providerPin struct {
	TrustName string `json:"trustName"`
	Root      string `json:"root,omitempty"` // PEM
}

// providerHost is a host as the provider's API returns it: what fjord reads,
// and what it must send back whole when it updates one.
type providerHost struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	ExtraNames      []string `json:"extraNames,omitempty"`
	URL             string   `json:"url"`
	Ref             string   `json:"ref"`
	Access          string   `json:"access"`
	TrustedNetworks []string `json:"trustedNetworks,omitempty"`
	Target          struct {
		Address         string `json:"address"`
		Port            int    `json:"port"`
		HTTPS           bool   `json:"https"`
		AcceptUntrusted bool   `json:"acceptUntrusted"`
	} `json:"target"`
	// OwnOrigin: the app wants requests from its own address (the stack's
	// x-fjord own_origin). Sent only when true, so a provider that predates
	// it is never handed a field it refuses.
	OwnOrigin bool `json:"ownOrigin,omitempty"`
	// Icon is "<hash>.<kind>" of the icon the provider shows for the name
	// (set with sendIcon, never sent back by input).
	Icon string `json:"icon,omitempty"`
}

// input is the host as the provider's PUT takes it: the editable fields
// only. The record it hands out carries more (id, url, names), and the
// provider refuses unknown fields; sending the record back broke rename
// and the port sync against the real thing while a lax fake passed.
func (h providerHost) input() map[string]any {
	extra := h.ExtraNames
	if extra == nil {
		extra = []string{}
	}
	nets := h.TrustedNetworks
	if nets == nil {
		nets = []string{}
	}
	in := map[string]any{
		"name": h.Name, "extraNames": extra, "target": h.Target, "access": h.Access,
		"trustedNetworks": nets, "ref": h.Ref,
	}
	if h.OwnOrigin {
		in["ownOrigin"] = true // absent keeps the provider's value
	}
	return in
}

// namesManifests caches which apps give names, by app id, for a minute:
// a catalog refresh (manual or scheduled) may change a manifest, and a
// cache that never expired kept the old answer until the next restart.
var namesManifests struct {
	sync.Mutex
	byApp map[string]namesManifest
}

type namesManifest struct {
	rp *manifest.NamesProvider
	at time.Time
}

// namesOf is the stack's x-fjord.provides.names, nil when its app declares
// none.
func (s *server) namesOf(ctx context.Context, st *stack.Stack) *manifest.NamesProvider {
	if st.State == nil || st.State.Origin.Type != "catalog" || st.State.Origin.AppID == "" {
		return nil
	}
	id := st.State.Origin.AppID
	namesManifests.Lock()
	c, ok := namesManifests.byApp[id]
	namesManifests.Unlock()
	if ok && time.Since(c.at) < time.Minute {
		return c.rp
	}
	if s.cat == nil {
		return nil
	}
	raw, err := s.cat.ManifestAny(ctx, id)
	if err != nil {
		return c.rp // not cached: the catalog may be back next time
	}
	m, err := manifest.Parse(string(raw))
	var rp *manifest.NamesProvider
	if err == nil {
		rp = m.Names
	}
	namesManifests.Lock()
	if namesManifests.byApp == nil {
		namesManifests.byApp = map[string]namesManifest{}
	}
	namesManifests.byApp[id] = namesManifest{rp: rp, at: time.Now()}
	namesManifests.Unlock()
	return rp
}

// findProvider is the names provider: the one linked by hand, else one
// installed here, else nil. A hand link wins: it holds a key the proxy gave
// this fjord, while a stack's key is whatever its install wrote, which the
// proxy may have dropped since.
func (s *server) findProvider(ctx context.Context) (*provider, error) {
	if p := s.linkedProvider(); p != nil {
		s.syncTrustedProxies(ctx, p)
		return p, nil
	}
	stacks, err := s.manager.List()
	if err != nil {
		return nil, err
	}
	for _, st := range stacks {
		rp := s.namesOf(ctx, st)
		if rp == nil {
			continue
		}
		// List reads no .env; the key is in it.
		full, err := s.manager.Get(st.Name)
		if err != nil {
			return nil, err
		}
		env := full.EnvMap()
		key := loadNamesStackKey(s.fjordRoot, st.Name)
		if key == "" {
			key = fillVar(rp.Key, env)
		}
		if key == "" {
			return nil, fmt.Errorf("%s has no pairing key in its settings; reinstall it from the store", st.Name)
		}
		p := &provider{Stack: st.Name, key: key, setupToken: fillVar(rp.SetupToken, env),
			pinPath: filepath.Join(s.fjordRoot, "secrets", "names-"+st.Name+".json")}
		p.pin = loadPin(p.pinPath)
		// full: List carries no compose, and the services come from it. No
		// address yet (just installed, still starting) is the provider with
		// an error, not no provider: the UI keeps looking until it answers.
		base, addrs, err := s.providerEndpoint(ctx, full, rp.Port)
		if err != nil {
			return p, err
		}
		p.base = base
		p.stackAddrs = addrs
		s.syncTrustedProxies(ctx, p)
		return p, nil
	}
	return nil, nil
}

// varName is VAR for "${VAR}", "" for a literal.
func varName(v string) string {
	if name, ok := strings.CutPrefix(v, "${"); ok && strings.HasSuffix(name, "}") {
		return strings.TrimSuffix(name, "}")
	}
	return ""
}

// fillVar fills a "${VAR}" from env; a literal comes back as it is.
func fillVar(v string, env map[string]string) string {
	if name, ok := strings.CutPrefix(v, "${"); ok && strings.HasSuffix(name, "}") {
		return env[strings.TrimSuffix(name, "}")]
	}
	return v
}

// providerBase is where the provider's API is reached from here: the
// address a browser would open the stack at (the same rule as Open) and
// the port itself when the container has an address of its own; else the
// container's bridge address, reachable from the host the daemon runs on.
func (s *server) providerBase(ctx context.Context, st *stack.Stack, port int) (string, error) {
	base, _, err := s.providerEndpoint(ctx, st, port)
	return base, err
}

func (s *server) providerEndpoint(ctx context.Context, st *stack.Stack, port int) (string, []string, error) {
	if port <= 0 || port > 65535 {
		return "", nil, fmt.Errorf("%s: provides.names.port %d is not a port", st.Name, port)
	}
	status, err := s.backendFor(st).Status(ctx, st)
	if err != nil {
		return "", nil, err
	}
	svcs := stackServices(st, status)
	var stackAddrs []string
	seenAddr := map[string]bool{}
	addStackAddr := func(a string) {
		a = strings.TrimSpace(a)
		if a != "" && !seenAddr[a] {
			seenAddr[a] = true
			stackAddrs = append(stackAddrs, a)
		}
	}
	for _, v := range svcs {
		if v.HostNet {
			addStackAddr("127.0.0.1")
			addStackAddr("::1")
			for _, ip := range hostIPv4sFn() {
				addStackAddr(ip)
			}
		}
		addStackAddr(v.Address)
		for _, ip := range v.Live {
			addStackAddr(ip)
		}
	}
	published := port
	host := linkHost(svcs, ownAddress)
	if host != "" {
		for _, v := range svcs {
			for _, p := range v.Ports {
				if p.ContainerPort == port && p.HostPort > 0 {
					published = p.HostPort
				}
			}
		}
	} else {
		// Published on this host: a browser goes to the host's address,
		// which the daemon does not know; but the daemon IS on the host,
		// where the container's own bridge address answers directly.
		for _, v := range svcs {
			if v.Address == "" {
				continue
			}
			if host == "" {
				host = v.Address
			}
			for _, p := range v.Ports {
				if p.ContainerPort == port {
					host = v.Address
				}
			}
		}
	}
	if host == "" {
		return "", stackAddrs, fmt.Errorf("%s is not running yet", st.Name)
	}
	return "https://" + net.JoinHostPort(host, strconv.Itoa(published)), stackAddrs, nil
}

func loadPin(path string) *providerPin {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var p providerPin
	if json.Unmarshal(b, &p) != nil || p.TrustName == "" {
		return nil
	}
	return &p
}

func (p *provider) savePin(pin *providerPin) error {
	if err := os.MkdirAll(filepath.Dir(p.pinPath), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(pin)
	if err := os.WriteFile(p.pinPath, b, 0o600); err != nil {
		return err
	}
	p.pin = pin
	return nil
}

// forgetPin drops what fjord trusted: the provider was set up again.
func (p *provider) forgetPin() {
	os.Remove(p.pinPath)
	p.pin = nil
}

// client is how fjord connects: verified against the pinned root (or the
// system roots for a provider with public certificates), or, before it
// is set up and has a root, not verified at all.
func (p *provider) client() *http.Client {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	switch {
	case p.pin == nil:
		cfg.InsecureSkipVerify = true
	default:
		cfg.ServerName = p.pin.TrustName
		if p.pin.Root != "" {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM([]byte(p.pin.Root))
			cfg.RootCAs = pool
		} else {
			cfg.RootCAs = p.publicRoots
		}
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}}
}

// errUntrusted: the provider's certificate is not the one fjord pinned.
var errUntrusted = errors.New("its certificate is not the one fjord trusts")

// providerStatus is what GET /api/v1/status says to fjord's key.
type providerStatus struct {
	Domain    string `json:"domain"`
	ProxyName string `json:"proxyName"`
	TrustURL  string `json:"trustUrl"`
	Setup     struct {
		Complete bool `json:"complete"`
	} `json:"setup"`
}

// status reads the provider's status and keeps the pin right: one that
// just finished setup gets pinned; one that no longer matches its pin is
// looked at without it: reset (setup to do again), the pin goes so the
// next setup pins afresh; given a new ending in its Settings (a new own
// name and a new root), it is pinned again under the new name. Anything
// else that does not match stays refused.
func (p *provider) status(ctx context.Context) (providerStatus, int, error) {
	var st providerStatus
	code, err := p.call(ctx, "GET", "/api/v1/status", nil, &st)
	if errors.Is(err, errUntrusted) {
		was := p.pin
		if was != nil && was.Root != "" {
			// Its own root when setup finished, public certificates now
			// (they arrive after: a free name, a DNS token). Checked first
			// so this path verifies against the public roots without ever
			// dropping TLS verification or sending the key unverified.
			p.pin = &providerPin{TrustName: was.TrustName}
			var pub providerStatus
			if code3, err3 := p.call(ctx, "GET", "/api/v1/status", nil, &pub); err3 == nil && pub.Setup.Complete && pub.ProxyName == was.TrustName {
				if err := p.savePin(p.pin); err != nil {
					return pub, code3, err
				}
				return pub, code3, nil
			}
			p.pin = was
		}
		if p.linked {
			return st, code, err
		}
		p.pin = nil
		var again providerStatus
		code2, err2 := p.call(ctx, "GET", "/api/v1/status", nil, &again)
		switch {
		case err2 == nil && !again.Setup.Complete:
			p.forgetPin()
			return again, http.StatusOK, nil
		case err2 == nil && again.Setup.Complete && again.ProxyName != "" && again.ProxyName != was.TrustName:
			p.forgetPin()
			if err := p.pinRoot(ctx, again.ProxyName); err != nil {
				return again, code2, fmt.Errorf("cannot take its root certificate: %v", err)
			}
			return again, code2, nil
		}
		p.pin = was
		return st, code, err
	}
	if err != nil {
		return st, code, err
	}
	if p.pin == nil && st.Setup.Complete && st.Domain != "" && st.ProxyName != "" {
		if err := p.pinRoot(ctx, st.ProxyName); err != nil {
			return st, code, fmt.Errorf("cannot take its root certificate: %v", err)
		}
	}
	return st, code, nil
}

// fetchPin fetches the provider's root (what its trust page serves) and
// validates its fingerprint without writing to disk.
func (p *provider) fetchPin(ctx context.Context, trustName string) (*providerPin, error) {
	var trust struct {
		Needed      bool   `json:"needed"`
		Fingerprint string `json:"fingerprint"`
		RootURL     string `json:"rootUrl"`
	}
	if _, err := p.callNoAuth(ctx, "GET", "/api/v1/trust", &trust); err != nil {
		return nil, err
	}
	if !trust.Needed {
		return &providerPin{TrustName: trustName}, nil
	}
	if trust.RootURL == "" || trust.Fingerprint == "" {
		return nil, errors.New("it has no root certificate yet")
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", p.base+trust.RootURL, nil)
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("the root is not a PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(cert.Raw)
	if !strings.EqualFold(strings.ReplaceAll(trust.Fingerprint, ":", ""), hex.EncodeToString(sum[:])) {
		return nil, errors.New("the root's fingerprint does not match what it reports")
	}
	return &providerPin{TrustName: trustName, Root: string(pem.EncodeToMemory(block))}, nil
}

// pinRoot fetches the provider's root (what its trust page serves) and
// pins it. The root's fingerprint must match what it says it is: a stray
// answer on the way does not get pinned.
func (p *provider) pinRoot(ctx context.Context, trustName string) error {
	pin, err := p.fetchPin(ctx, trustName)
	if err != nil {
		return err
	}
	return p.savePin(pin)
}

// call is one request to the provider's API. out may be nil.
func (p *provider) call(ctx context.Context, method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	return p.send(ctx, method, path, body, "application/json", out)
}

func (p *provider) callNoAuth(ctx context.Context, method, path string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, nil)
	if err != nil {
		return 0, err
	}
	resp, err := p.client().Do(req)
	if err != nil {
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return 0, errUntrusted
		}
		return 0, fmt.Errorf("%s is not answering at %s", p.Stack, p.base)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s: %s", path, resp.Status)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// send is call with a body that is not JSON (an icon).
func (p *provider) send(ctx context.Context, method, path string, body io.Reader, contentType string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := p.client().Do(req)
	if err != nil {
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return 0, errUntrusted
		}
		return 0, fmt.Errorf("%s is not answering at %s", p.Stack, p.base)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return resp.StatusCode, fmt.Errorf("%s no longer accepts fjord's key (removed under Connected apps?)", p.Stack)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil && resp.StatusCode/100 == 2 {
			return resp.StatusCode, err
		}
	}
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusConflict {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return resp.StatusCode, errors.New(e.Error)
	}
	return resp.StatusCode, nil
}

func (p *provider) hosts(ctx context.Context) ([]providerHost, error) {
	var out struct {
		Hosts []providerHost `json:"hosts"`
	}
	_, err := p.call(ctx, "GET", "/api/v1/hosts", nil, &out)
	return out.Hosts, err
}

// validNameKey is a stack, or "<stack>/<service>" for one app of a stack of
// several (crafting-apps/photocraft).
func validNameKey(key string) bool {
	st, svc, many := strings.Cut(key, "/")
	return stack.ValidName(st) && (!many || stack.ValidName(svc))
}

// nameRef ties a host to the app it names, so fjord finds it again.
func nameRef(stackName string) string {
	return "fjord:" + instanceID + ":" + stackName
}

// ownKey is the stack (or stack/app) behind a ref this fjord made, by its
// id, or by its host name as refs were written before the id existed.
func ownKey(ref string) (string, bool) {
	if key, ok := strings.CutPrefix(ref, nameRef("")); ok {
		return key, true
	}
	host, _ := os.Hostname()
	return strings.CutPrefix(ref, "fjord:"+strings.SplitN(host, ".", 2)[0]+":")
}

// namesView is GET /api/names.
type namesView struct {
	// Provider is the stack that gives names; "" when none is installed.
	Provider string `json:"provider,omitempty"`
	// SetupToken opens the provider's own setup, until it is done.
	SetupToken string `json:"setupToken,omitempty"`
	Ready      bool   `json:"ready"`
	Domain     string `json:"domain,omitempty"`
	// TrustName is the provider's own name (proxy.<ending>): a browser
	// that loads it over HTTPS trusts the provider.
	TrustName string `json:"trustName,omitempty"`
	TrustURL  string `json:"trustUrl,omitempty"`
	// Disconnected: the provider refuses fjord's key (turned off in its
	// Settings). Its names still work; fjord cannot change them.
	Disconnected bool `json:"disconnected,omitempty"`
	// Names are the hosts fjord made, by stack.
	Names map[string]providerHost `json:"names,omitempty"`
	// Taken are the labels every other host on the provider holds (another
	// fjord's, or made by hand), so a suggested name is free before it is
	// offered, not refused after.
	Taken []string `json:"taken,omitempty"`
	// HandMade is where the hosts made by hand point, and HostAddrs is this
	// host's addresses: an app one of them already points at is not offered
	// a second name.
	HandMade  []handMadeTarget `json:"handMade,omitempty"`
	HostAddrs []string         `json:"hostAddrs,omitempty"`
	Error     string           `json:"error,omitempty"`
	// Linked: the provider was linked by hand (Settings, Names), not
	// installed here. Self is this fjord, as providers see it.
	Linked bool `json:"linked,omitempty"`
	// LinkAddrs are the addresses a linked proxy's name resolves to: a
	// stack here at one of them is that proxy, and its page offers names.
	LinkAddrs []string  `json:"linkAddrs,omitempty"`
	Self      *Instance `json:"self,omitempty"`
}

func (s *server) namesState(ctx context.Context) namesView {
	self := s.instance()
	p, err := s.findProvider(ctx)
	if p == nil || err != nil {
		v := namesView{Self: &self}
		if p != nil {
			v.Provider = p.Stack
			v.Linked = p.linked
			// The token is in the stack's .env from the moment it is
			// saved: Open carries it while the provider is still coming
			// up, so the first click lands on its setup verified, not on
			// a page asking for a token from the log (jupiter, 2026-10-26).
			v.SetupToken = stillSettingUp(p)
		}
		if err != nil {
			v.Error = err.Error()
		}
		return v
	}
	v := namesView{Provider: p.Stack, Linked: p.linked, Self: &self}
	if p.linked {
		if u, err := url.Parse(p.base); err == nil {
			lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			v.LinkAddrs, _ = net.DefaultResolver.LookupHost(lctx, u.Hostname())
			cancel()
		}
	}
	st, code, err := p.status(ctx)
	if err != nil {
		v.Disconnected = code == http.StatusUnauthorized
		v.Error = err.Error()
		if !v.Disconnected {
			v.SetupToken = stillSettingUp(p) // not answering yet: see above
		}
		return v
	}
	if !st.Setup.Complete {
		v.SetupToken = p.setupToken
	}
	v.Domain, v.TrustName, v.TrustURL = st.Domain, st.ProxyName, st.TrustURL
	v.Ready = st.Setup.Complete && st.Domain != ""
	if !v.Ready {
		return v
	}
	s.sayHello(ctx, p, self)
	hosts, err := p.hosts(ctx)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	v.Names = map[string]providerHost{}
	for _, h := range hosts {
		if name, ok := ownKey(h.Ref); ok {
			v.Names[name] = h
		}
	}
	v.Taken = takenNames(hosts)
	v.HandMade = handMadeTargets(hosts)
	v.HostAddrs = hostIPv4sFn()
	return v
}

// stillSettingUp is the setup token for a provider fjord has never seen
// set up (no pin yet): one still coming up. A provider that was set up and
// cannot be asked now (a certificate, a timeout) has a problem to show, not
// a setup to finish: jupiter's page said Finish setup for a certificate it
// did not trust yet (2026-10-28).
func stillSettingUp(p *provider) string {
	if p.pin != nil {
		return ""
	}
	return p.setupToken
}

// sayHello tells the provider who this fjord is (id, name, the address it
// is opened at), once per change: an installer paired before fjord had an
// id, or one renamed since, is then listed like every other fjord.
func (s *server) sayHello(ctx context.Context, p *provider, self Instance) {
	s.helloMu.Lock()
	origin := s.origin
	key := strings.Join([]string{p.base, self.ID, self.Label(), origin}, "|")
	said := s.hello == key
	s.helloMu.Unlock()
	if said {
		return
	}
	body := map[string]string{"id": self.ID, "name": self.Label(), "url": origin}
	if _, err := p.call(ctx, "PUT", "/api/v1/me", body, nil); err != nil {
		return // an older provider has no /me; nothing lost
	}
	s.helloMu.Lock()
	s.hello = key
	s.helloMu.Unlock()
}

// handMadeTarget is where a host fjord did not make points.
type handMadeTarget struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
}

// handMadeTargets is the target of every host with no ref. A ref is a host
// some fjord or other tool made and keeps; only one made by hand has none.
func handMadeTargets(hosts []providerHost) []handMadeTarget {
	var out []handMadeTarget
	for _, h := range hosts {
		if h.Ref == "" && h.Target.Address != "" {
			out = append(out, handMadeTarget{h.Target.Address, h.Target.Port})
		}
	}
	return out
}

// takenNames is every label on the provider that is not this fjord's own,
// sorted, each once.
func takenNames(hosts []providerHost) []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range hosts {
		if _, own := ownKey(h.Ref); own {
			continue
		}
		for _, n := range append([]string{h.Name}, h.ExtraNames...) {
			if n != "" && !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	sort.Strings(out)
	return out
}

// handleNames is /api/names. GET: is there a provider, is it set up, and
// which apps have names. POST: give apps names.
func (s *server) handleNames(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		// The address this browser uses is the one a provider should show
		// as the way back here.
		s.recordOrigin(r)
		writeJSONValue(w, s.namesState(ctx))
	case http.MethodPost:
		s.addNames(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// nameRequest is one app to give a name. The address and port are the ones
// a browser opens it at (the page knows them, from the same rule as Open);
// the provider is on the same network as that browser.
type nameRequest struct {
	Stack   string `json:"stack"`
	Label   string `json:"label"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	HTTPS   bool   `json:"https"`
	// ownOrigin is the stack's x-fjord own_origin, read here, not taken
	// from the page.
	ownOrigin bool
	// icon is the stack's icon file, sent after the name is made.
	icon string
	// fallbacks are internal target candidates (such as an AppJail NAT
	// jail's ajnet IP) tried when host-published candidates are unreachable.
	fallbacks []targetCandidate
}

type targetCandidate struct {
	Address string
	Port    int
}

type probeResult struct {
	Reachable     bool `json:"reachable"`
	HTTPS         bool `json:"https"`
	UntrustedCert bool `json:"untrustedCert"`
	Self          bool `json:"self"` // the provider's own 80 or 443: a name there would loop
}

type nameResult struct {
	Stack string        `json:"stack"`
	Host  *providerHost `json:"host,omitempty"`
	Error string        `json:"error,omitempty"`
}

// addNames is POST /api/names: give each app a name. Each target is probed
// from the provider first; one it cannot reach gets no name (a name that
// opens nothing is worse than none) and says why.
func (s *server) addNames(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Names []nameRequest `json:"names"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	p, err := s.findProvider(ctx)
	if err != nil || p == nil {
		http.Error(w, cmpErr(err, "nothing installed gives names"), http.StatusConflict)
		return
	}
	out := make([]nameResult, 0, len(req.Names))
	for _, n := range req.Names {
		stackName, svc, _ := strings.Cut(n.Stack, "/")
		if st, err := s.manager.Get(stackName); err == nil {
			n.ownOrigin = wantsOwnOrigin(st)
			n.icon = stackIcon(st)
			if strings.TrimSpace(st.Director) != "" {
				if status, err := s.backendFor(st).Status(ctx, st); err == nil {
					views := stackServices(st, status)
					if linkHost(views, ownAddress) == "" {
						n.fallbacks = directorFallbacks(st, views, svc)
					}
				}
			}
		}
		res := p.name(ctx, n)
		if res.Host != nil {
			s.applyNameEnvLater(n.Stack)
		}
		out = append(out, res)
	}
	writeJSONValue(w, map[string]any{"results": out})
}

func cmpErr(err error, fallback string) string {
	if err != nil {
		return err.Error()
	}
	return fallback
}

func (p *provider) probeTarget(ctx context.Context, candidates []targetCandidate) (targetCandidate, probeResult, []string, int, error) {
	var pr probeResult
	var tried []string
	for _, c := range candidates {
		if c.Address == "" || c.Port <= 0 {
			continue
		}
		pr = probeResult{}
		q := url.Values{"address": {c.Address}, "port": {strconv.Itoa(c.Port)}}
		if code, err := p.call(ctx, "GET", "/api/v1/probe?"+q.Encode(), nil, &pr); err != nil {
			return targetCandidate{}, probeResult{}, tried, code, err
		}
		if pr.Reachable && !pr.Self {
			return c, pr, tried, http.StatusOK, nil
		}
		pr.Reachable = false // reached only itself, the last try included
		tried = append(tried, fmt.Sprintf("%s:%d", c.Address, c.Port))
	}
	return targetCandidate{}, pr, tried, http.StatusOK, nil
}

func (p *provider) name(ctx context.Context, n nameRequest) nameResult {
	res := nameResult{Stack: n.Stack}
	if !validNameKey(n.Stack) {
		res.Error = "not an app"
		return res
	}
	// The address is the one the browser reached fjord on. A provider on
	// another machine may not reach it (a host on two networks, opened from
	// the one the provider is not on): try this host's other addresses
	// before giving up, and name every address tried when none works.
	var candidates []targetCandidate
	for _, addr := range addressCandidates(n.Address, hostIPv4sFn()) {
		candidates = append(candidates, targetCandidate{Address: addr, Port: n.Port})
	}
	for _, fb := range n.fallbacks {
		if fb.Address != "" && fb.Port > 0 && !slices.Contains(candidates, fb) {
			candidates = append(candidates, fb)
		}
	}
	hit, pr, tried, _, err := p.probeTarget(ctx, candidates)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if !pr.Reachable {
		res.Error = fmt.Sprintf("%s cannot reach %s", p.Stack, strings.Join(tried, " or "))
		return res
	}
	body := map[string]any{
		"name":   nameLabel(cmpStr(n.Label, n.Stack)),
		"target": map[string]any{"address": hit.Address, "port": hit.Port, "https": pr.HTTPS, "acceptUntrusted": pr.UntrustedCert},
		"access": "home",
		"ref":    nameRef(n.Stack),
	}
	if n.ownOrigin {
		body["ownOrigin"] = true
	}
	var h providerHost
	if _, err := p.call(ctx, "POST", "/api/v1/hosts", body, &h); err != nil {
		res.Error = err.Error()
		return res
	}
	p.sendIcon(ctx, &h, n.icon)
	res.Host = &h
	return res
}

// stackIcon is the path of the icon fjord shows for the stack, or "".
func stackIcon(st *stack.Stack) string {
	if st.Icon == "" || st.Dir == "" {
		return ""
	}
	return filepath.Join(st.Dir, st.Icon)
}

// sendIcon gives the provider the app's icon for one name, so its list of
// names shows the same picture fjord does. Only when the provider has no
// icon or another one for it; clears the provider's icon via DELETE when path
// is empty and the provider currently has one. Best effort: the name works
// without it, and a provider that predates icons or icon deletion answers 404
// or 405 and is left alone.
func (p *provider) sendIcon(ctx context.Context, h *providerHost, path string) {
	if path == "" {
		if h.Icon == "" {
			return
		}
		code, err := p.send(ctx, http.MethodDelete, "/api/v1/hosts/"+url.PathEscape(h.ID)+"/icon", nil, "", nil)
		switch {
		case code == http.StatusNotFound || code == http.StatusMethodNotAllowed:
		case err != nil:
			log.Printf("[names] %s: its icon was not cleared: %v", h.Name, err)
		default:
			h.Icon = ""
		}
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	p.sendIconBytes(ctx, h, b)
}

func (p *provider) sendIconBytes(ctx context.Context, h *providerHost, b []byte) {
	if len(b) == 0 {
		return
	}
	if len(b) > maxStackIconBytes {
		log.Printf("[names] %s: icon exceeds %d KB limit, skipped", h.Name, maxStackIconBytes>>10)
		return
	}
	sum := sha256.Sum256(b)
	if strings.HasPrefix(h.Icon, hex.EncodeToString(sum[:8])+".") {
		return
	}
	var out providerHost
	code, err := p.send(ctx, "PUT", "/api/v1/hosts/"+url.PathEscape(h.ID)+"/icon", bytes.NewReader(b), "application/octet-stream", &out)
	switch {
	case code == http.StatusNotFound || code == http.StatusMethodNotAllowed:
	case err != nil:
		log.Printf("[names] %s: its icon was not sent: %v", h.Name, err)
	default:
		h.Icon = out.Icon
	}
}

// hostIPv4sFn is overridden in tests to supply deterministic host addresses.
var hostIPv4sFn = hostIPv4s

// hostSubnetsFn is overridden in tests to supply deterministic host subnets.
var hostSubnetsFn = hostSubnets

type unverifiedTargetKey struct {
	base   string
	hostID string
}

type unverifiedTargetEntry struct {
	stackName string
	target    targetCandidate
}

// unverifiedTargets tracks proxy targets committed on a final retry before the
// container started listening, so a subsequent sync reprobes TLS scheme flags
// once the app answers and clears the mark once verified.
var unverifiedTargets struct {
	sync.Mutex
	byHost map[unverifiedTargetKey]unverifiedTargetEntry
}

func isTargetUnverified(base, hostID, addr string, port int) bool {
	if base == "" || hostID == "" {
		return false
	}
	unverifiedTargets.Lock()
	e, ok := unverifiedTargets.byHost[unverifiedTargetKey{base: base, hostID: hostID}]
	unverifiedTargets.Unlock()
	return ok && e.target.Address == addr && e.target.Port == port
}

func markTargetUnverified(base, hostID, stackName string, tc targetCandidate) {
	if base == "" || hostID == "" {
		return
	}
	unverifiedTargets.Lock()
	if unverifiedTargets.byHost == nil {
		unverifiedTargets.byHost = map[unverifiedTargetKey]unverifiedTargetEntry{}
	}
	unverifiedTargets.byHost[unverifiedTargetKey{base: base, hostID: hostID}] = unverifiedTargetEntry{
		stackName: stackName,
		target:    tc,
	}
	unverifiedTargets.Unlock()
}

func clearTargetUnverified(base, hostID string) {
	if base == "" || hostID == "" {
		return
	}
	unverifiedTargets.Lock()
	delete(unverifiedTargets.byHost, unverifiedTargetKey{base: base, hostID: hostID})
	unverifiedTargets.Unlock()
}

func clearStackUnverifiedTargets(stackName string) {
	if stackName == "" {
		return
	}
	unverifiedTargets.Lock()
	for k, v := range unverifiedTargets.byHost {
		if v.stackName == stackName {
			delete(unverifiedTargets.byHost, k)
		}
	}
	unverifiedTargets.Unlock()
}

func hasUnverifiedTargets(stackName string) bool {
	if stackName == "" {
		return false
	}
	unverifiedTargets.Lock()
	defer unverifiedTargets.Unlock()
	for _, v := range unverifiedTargets.byHost {
		if v.stackName == stackName {
			return true
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	h := normalizeHostHeader(host)
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func isLoopbackOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return isLoopbackHost(u.Host)
}

func (s *server) recordOrigin(r *http.Request) {
	if r == nil || isLocalSocket(r) {
		return
	}
	o := s.trustedRequestOrigin(r)
	if o == "" {
		return
	}
	host := normalizeHostHeader(r.Host)
	if host == "" {
		return
	}
	if net.ParseIP(host) != nil && !s.isOwnOrLoopbackIP(host) {
		return
	}
	loopback := isLoopbackHost(host)
	if loopback {
		if sh := loadSettings(s.fjordRoot).SelfHTTPS; sh != nil && sh.Enabled && sh.Hostname != "" {
			return
		}
	}
	s.helloMu.Lock()
	if !loopback || s.origin == "" || isLoopbackOrigin(s.origin) {
		s.origin = o
	}
	s.helloMu.Unlock()
}

// hostIPv4s is this host's own IPv4 addresses, loopback left out.
func hostIPv4s() []string {
	var out []string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil && !ipnet.IP.IsLoopback() {
			out = append(out, ipnet.IP.String())
		}
	}
	return out
}

// addressCandidates is where the provider is asked to reach the app, in
// order: the address the browser used, then this host's others when that
// was one of them. A loopback address is the browser sitting on the host
// itself (http://localhost:3567): no provider elsewhere can reach that, so
// the host's own addresses stand in for it from the start. A host name is
// this host too (an app's own address is always an IP), but it may resolve
// to the provider itself, so its addresses go first and the name last.
func addressCandidates(addr string, own []string) []string {
	ip := net.ParseIP(addr)
	if addr == "" || addr == "localhost" || (ip != nil && ip.IsLoopback()) {
		if len(own) > 0 {
			return own
		}
		return []string{addr}
	}
	if ip == nil {
		return append(append([]string{}, own...), addr)
	}
	return append([]string{addr}, otherHostAddresses(addr, own)...)
}

// otherHostAddresses is the host's addresses worth trying after failed, in
// order: none unless failed is one of them, since an app on an address of
// its own is not on this host at all.
func otherHostAddresses(failed string, own []string) []string {
	mine := false
	for _, a := range own {
		if a == failed {
			mine = true
		}
	}
	if !mine {
		return nil
	}
	var out []string
	for _, a := range own {
		if a != failed {
			out = append(out, a)
		}
	}
	return out
}

func cmpStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// nameLabel makes a stack name into a name label: lower case, letters,
// digits and dashes, no dash at either end.
func nameLabel(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == ' ' || r == '.':
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// handleName is /api/names/<stack>. DELETE takes the app's name away (the
// provider keeps it restorable for a day). PUT {"label"} changes it: the
// host keeps its id, target and access, only the name is new.
func (s *server) handleName(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/api/names/")
	if !validNameKey(key) {
		http.Error(w, "not an app", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	switch r.Method {
	case http.MethodDelete:
		if err := s.forgetName(ctx, key); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		s.applyNameEnvLater(key)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPut:
		var req struct {
			Label string `json:"label"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
			http.Error(w, "invalid JSON payload", http.StatusBadRequest)
			return
		}
		if nameLabel(req.Label) == "" {
			http.Error(w, "not a name: letters, digits and dashes", http.StatusBadRequest)
			return
		}
		p, err := s.findProvider(ctx)
		if err != nil || p == nil {
			http.Error(w, cmpErr(err, "nothing installed gives names"), http.StatusConflict)
			return
		}
		h, err := p.rename(ctx, key, req.Label)
		if errors.Is(err, errNoName) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		s.applyNameEnvLater(key)
		writeJSONValue(w, h)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// errNoName: the app has no name to change.
var errNoName = errors.New("it has no name")

// rename gives one app's name (key: a stack, or "<stack>/<service>") a new
// label. The provider says no when the label is taken, in its own words.
func (p *provider) rename(ctx context.Context, key, label string) (providerHost, error) {
	hosts, err := p.hosts(ctx)
	if err != nil {
		return providerHost{}, err
	}
	ref := nameRef(key)
	for _, h := range hosts {
		if h.Ref != ref {
			continue
		}
		h.Name = nameLabel(label)
		if _, err := p.call(ctx, "PUT", "/api/v1/hosts/"+url.PathEscape(h.ID), h.input(), &h); err != nil {
			return providerHost{}, err
		}
		return h, nil
	}
	return providerHost{}, errNoName
}

// forgetName removes the names fjord gave key: one app's
// ("crafting-apps/photocraft"), or a stack's, which is all of its apps'.
func (s *server) forgetName(ctx context.Context, key string) error {
	p, err := s.findProvider(ctx)
	if err != nil || p == nil {
		return err
	}
	return p.forget(ctx, key)
}

// forget removes every name of one stack (or stack/app) from the provider.
func (p *provider) forget(ctx context.Context, key string) error {
	hosts, err := p.hosts(ctx)
	if err != nil {
		return err
	}
	// By ownKey, not the id form alone: a record written before this fjord
	// had an id carries its host name, and zensical's name outlived its
	// stack on netlab (2026-10-26) because only the id form was matched.
	for _, h := range hosts {
		k, own := ownKey(h.Ref)
		if own && (k == key || strings.HasPrefix(k, key+"/")) {
			if _, err := p.call(ctx, "DELETE", "/api/v1/hosts/"+url.PathEscape(h.ID), nil, nil); err != nil {
				return err
			}
			clearTargetUnverified(p.base, h.ID)
		}
	}
	return nil
}

// forgetNamesAfterDelete is the delete hook: a deleted app's name goes too.
// Best effort and in the background; the delete has already succeeded.
func (s *server) forgetNamesAfterDelete(stackName string) {
	clearStackUnverifiedTargets(stackName)
	hadPin := false
	if stackName != "" && !strings.ContainsAny(stackName, `/\`) {
		if _, err := os.Stat(filepath.Join(s.fjordRoot, "secrets", "names-"+stackName+".json")); err == nil {
			hadPin = true
		}
	}
	forgetProviderPin(s.fjordRoot, stackName)
	if hadPin && s.linkedProvider() == nil {
		s.clearSelfHTTPSLocal()
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.forgetName(ctx, stackName); err != nil {
			log.Printf("[names] %s deleted, but its name stays: %v", stackName, err)
		}
		if sh := loadSettings(s.fjordRoot).SelfHTTPS; sh != nil && sh.Enabled && s.linkedProvider() == nil {
			if p, err := s.findProvider(ctx); err == nil && p == nil {
				s.clearSelfHTTPSLocal()
			}
		}
	}()
}

// forgetProviderPin drops the certificate fjord pinned for a names
// provider installed as this stack. A reinstalled provider makes a new
// root; the old pin then refused it for good ("its certificate is not the
// one fjord trusts", netlab 2026-10-26). Not a provider: there is no file.
func forgetProviderPin(fjordRoot, stackName string) {
	if stackName == "" || strings.ContainsAny(stackName, `/\`) {
		return
	}
	os.Remove(filepath.Join(fjordRoot, "secrets", "names-"+stackName+".json"))
	os.Remove(namesStackKeyPath(fjordRoot, stackName))
}

func writeJSONValue(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// syncTargets keeps a stack's names pointing where the app is. Names are
// made with the address and port a browser opens the app at; a DHCP lease
// that moved, a stack put on another network, or a port changed on Apply
// left them pointing at nothing. Called from the status loop whenever
// where Open goes changed, with the stack's current status; best effort.
var syncTargetRetryDelays = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	3 * time.Second,
	5 * time.Second,
}

func (s *server) syncTargets(st *stack.Stack, status engine.StackStatus) {
	stackName := st.Name
	s.syncMu.Lock()
	if s.syncing == nil {
		s.syncing = map[string]bool{}
	}
	if s.pendingSync == nil {
		s.pendingSync = map[string]bool{}
	}
	if s.syncing[stackName] {
		s.pendingSync[stackName] = true
		s.syncMu.Unlock()
		return
	}
	s.syncing[stackName] = true
	delete(s.pendingSync, stackName)
	s.syncMu.Unlock()

	go func() {
		defer func() {
			s.syncMu.Lock()
			delete(s.syncing, stackName)
			delete(s.pendingSync, stackName)
			s.syncMu.Unlock()
		}()
		refresh := func(ctx context.Context, curSt *stack.Stack, curStatus engine.StackStatus) (*stack.Stack, engine.StackStatus, bool) {
			if s.manager != nil {
				fresh, err := s.manager.Get(stackName)
				if err != nil || fresh == nil {
					return nil, curStatus, false
				}
				curSt = fresh
			}
			if be := s.backendFor(curSt); be != nil {
				if freshStatus, err := be.Status(ctx, curSt); err == nil {
					curStatus = freshStatus
				}
			}
			return curSt, curStatus, true
		}
		curSt, curStatus := st, status
		for {
			if err := s.runSyncTargetsPass(curSt, curStatus, refresh); err != nil {
				log.Printf("[names] %s: %v", stackName, err)
			}
			s.syncMu.Lock()
			if !s.pendingSync[stackName] {
				delete(s.syncing, stackName)
				s.syncMu.Unlock()
				return
			}
			delete(s.pendingSync, stackName)
			s.syncMu.Unlock()
			rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
			var ok bool
			curSt, curStatus, ok = refresh(rctx, curSt, curStatus)
			rcancel()
			if !ok {
				return
			}
		}
	}()
}

func (s *server) runSyncTargetsPass(
	st *stack.Stack,
	status engine.StackStatus,
	refresh func(context.Context, *stack.Stack, engine.StackStatus) (*stack.Stack, engine.StackStatus, bool),
) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	for try := 0; try <= len(syncTargetRetryDelays); try++ {
		if try > 0 {
			t := time.NewTimer(syncTargetRetryDelays[try-1])
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
			var ok bool
			st, status, ok = refresh(ctx, st, status)
			if !ok {
				return nil
			}
		}
		err = s.syncTargetsAttempt(ctx, st, status, try == len(syncTargetRetryDelays))
		if err == nil || !strings.Contains(err.Error(), "cannot reach") {
			break
		}
	}
	return err
}

// providerUnpinned reports whether st is this fjord's names provider and
// has not had its root certificate pinned yet.
func (s *server) providerUnpinned(st *stack.Stack) bool {
	if s.linkedProvider() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.namesOf(ctx, st) == nil {
		return false
	}
	return loadPin(filepath.Join(s.fjordRoot, "secrets", "names-"+st.Name+".json")) == nil
}

func (s *server) syncTargetsNow(ctx context.Context, st *stack.Stack, status engine.StackStatus) error {
	return s.syncTargetsAttempt(ctx, st, status, true)
}

func (s *server) syncTargetsAttempt(ctx context.Context, st *stack.Stack, status engine.StackStatus, finalTry bool) error {
	p, err := s.findProvider(ctx)
	if err != nil || p == nil {
		return err
	}
	if p.Stack == st.Name {
		ps, _, err := p.status(ctx)
		if err == nil && ps.Setup.Complete && ps.Domain != "" {
			s.sayHello(ctx, p, s.instance())
		}
		return err
	}
	return p.syncStackAttempt(ctx, st, status, finalTry)
}

// syncStackIcon pushes or clears a stack's icon on the names provider without
// probing host ports or altering target addresses. Used when an icon changes
// while the stack is not running.
func (s *server) syncStackIcon(st *stack.Stack) {
	if st == nil {
		return
	}
	stackName := st.Name
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cur := st
		if s.manager != nil {
			if fresh, err := s.manager.Get(stackName); err == nil && fresh != nil {
				cur = fresh
			}
		}
		p, err := s.findProvider(ctx)
		if err != nil || p == nil {
			return
		}
		if err := p.syncStackIconOnly(ctx, cur); err != nil {
			log.Printf("[names] %s: %v", stackName, err)
		}
	}()
}

func (p *provider) pinnedHosts(ctx context.Context) ([]providerHost, error) {
	if p.pin == nil {
		ps, _, err := p.status(ctx)
		if err != nil || !ps.Setup.Complete {
			return nil, err
		}
	}
	hosts, err := p.hosts(ctx)
	if errors.Is(err, errUntrusted) {
		// Its certificate changed (a new ending, or a reset): status()
		// sorts the pin out; nobody has to open fjord's page for that.
		if _, _, err := p.status(ctx); err != nil {
			return nil, err
		}
		hosts, err = p.hosts(ctx)
	}
	if err != nil {
		return nil, err
	}
	return hosts, nil
}

func (p *provider) syncStackIconOnly(ctx context.Context, st *stack.Stack) error {
	hosts, err := p.pinnedHosts(ctx)
	if err != nil {
		return err
	}
	icon := stackIcon(st)
	for _, h := range hosts {
		key, ok := ownKey(h.Ref)
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(key, "/")
		if name != st.Name {
			continue
		}
		p.sendIcon(ctx, &h, icon)
	}
	return nil
}

func (p *provider) probeSingleTarget(
	ctx context.Context,
	key, addr string,
	port int,
	finalTry bool,
	curHTTPS, curUntrusted bool,
) (https, untrusted, verified bool, err error) {
	_, pr, tried, code, err := p.probeTarget(ctx, []targetCandidate{{Address: addr, Port: port}})
	switch {
	case code == http.StatusNotFound || code == http.StatusMethodNotAllowed:
		return curHTTPS, curUntrusted, true, nil
	case err != nil:
		return curHTTPS, curUntrusted, false, fmt.Errorf("%s is at %s:%d now, but probing failed: %v", key, addr, port, err)
	case !pr.Reachable:
		if !finalTry {
			return curHTTPS, curUntrusted, false, fmt.Errorf("%s cannot reach %s", p.Stack, strings.Join(tried, " or "))
		}
		return curHTTPS, curUntrusted, false, nil
	default:
		return pr.HTTPS, pr.UntrustedCert, true, nil
	}
}

// syncStack re-points every name of one stack that no longer matches
// where the app is.
func (p *provider) syncStack(ctx context.Context, st *stack.Stack, status engine.StackStatus) error {
	return p.syncStackAttempt(ctx, st, status, true)
}

func (p *provider) syncStackAttempt(ctx context.Context, st *stack.Stack, status engine.StackStatus, finalTry bool) error {
	hosts, err := p.pinnedHosts(ctx)
	if err != nil {
		return err
	}
	views := stackServices(st, status)
	icon := stackIcon(st)
	for _, h := range hosts {
		key, ok := ownKey(h.Ref)
		if !ok {
			continue
		}
		name, svc, _ := strings.Cut(key, "/")
		if name != st.Name {
			continue
		}
		// Names made before the provider took icons get one here: this
		// runs on fjordd's first look at every running stack.
		p.sendIcon(ctx, &h, icon)
		if status.State != "" && status.State != "running" {
			continue
		}
		addr, port := currentTarget(st, views, svc, h.Target.Port, ownAddress)
		if port == 0 {
			continue
		}
		https, untrusted := h.Target.HTTPS, h.Target.AcceptUntrusted
		probed, verified := false, false
		if addr == "" {
			ownIPs := hostIPv4sFn()
			fallbacks := directorFallbacks(st, views, svc)
			cur := targetCandidate{Address: h.Target.Address, Port: h.Target.Port}
			switch {
			case slices.Contains(ownIPs, h.Target.Address):
				addr = h.Target.Address
				if port != h.Target.Port || isTargetUnverified(p.base, h.ID, addr, port) {
					probed = true
					https, untrusted, verified, err = p.probeSingleTarget(ctx, key, addr, port, finalTry, https, untrusted)
					if err != nil {
						return err
					}
				}
			case slices.Contains(fallbacks, cur):
				addr, port = cur.Address, cur.Port
			case !wasFjordManagedAddr(st, h.Target.Address, ownIPs):
				addr = h.Target.Address
			default:
				var candidates []targetCandidate
				for _, ip := range ownIPs {
					candidates = append(candidates, targetCandidate{Address: ip, Port: port})
				}
				for _, fb := range fallbacks {
					if !slices.Contains(candidates, fb) {
						candidates = append(candidates, fb)
					}
				}
				if len(candidates) == 0 {
					addr = h.Target.Address
				} else {
					hit, pr, tried, code, err := p.probeTarget(ctx, candidates)
					switch {
					case code == http.StatusNotFound || code == http.StatusMethodNotAllowed:
						probed, verified = true, true
						addr = h.Target.Address
					case err != nil:
						return fmt.Errorf("%s is at port %d now, but probing failed: %v", key, port, err)
					case !pr.Reachable:
						return fmt.Errorf("%s cannot reach %s", p.Stack, strings.Join(tried, " or "))
					default:
						probed, verified = true, true
						addr, port = hit.Address, hit.Port
						https, untrusted = pr.HTTPS, pr.UntrustedCert
					}
				}
			}
		} else if addr != h.Target.Address || port != h.Target.Port || isTargetUnverified(p.base, h.ID, addr, port) {
			probed = true
			https, untrusted, verified, err = p.probeSingleTarget(ctx, key, addr, port, finalTry, https, untrusted)
			if err != nil {
				return err
			}
		}
		if addr == h.Target.Address && port == h.Target.Port && https == h.Target.HTTPS && untrusted == h.Target.AcceptUntrusted {
			if probed {
				if verified {
					clearTargetUnverified(p.base, h.ID)
				} else {
					markTargetUnverified(p.base, h.ID, st.Name, targetCandidate{Address: addr, Port: port})
				}
			}
			continue
		}
		h.Target.Address, h.Target.Port = addr, port
		h.Target.HTTPS, h.Target.AcceptUntrusted = https, untrusted
		if _, err := p.call(ctx, "PUT", "/api/v1/hosts/"+url.PathEscape(h.ID), h.input(), nil); err != nil {
			return fmt.Errorf("%s is at %s:%d now, but its name was not updated: %v", key, addr, port, err)
		}
		if probed {
			if verified {
				clearTargetUnverified(p.base, h.ID)
			} else {
				markTargetUnverified(p.base, h.ID, st.Name, targetCandidate{Address: addr, Port: port})
			}
		} else {
			clearTargetUnverified(p.base, h.ID)
		}
		log.Printf("[names] %s is at %s:%d now; its name follows", key, addr, port)
	}
	return nil
}

// wasFjordManagedAddr reports whether addr looks like an IP previously owned
// by this host, a Fjord-managed LAN network, or an AppJail jail for st, rather
// than a hostname (like nas.local) or a hand-edited external address.
func wasFjordManagedAddr(st *stack.Stack, addr string, ownIPs []string) bool {
	ip := net.ParseIP(addr)
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	for _, n := range hostnet.List() {
		if !ownAddress(n.Name) || n.Subnet == "" {
			continue
		}
		if hostnet.InSubnet(addr, n.Subnet) {
			return true
		}
	}
	for _, s := range hostSubnetsFn() {
		if s.Contains(ip4) {
			return true
		}
	}
	for _, own := range ownIPs {
		if oip := net.ParseIP(own).To4(); oip != nil && oip[0] == ip4[0] && oip[1] == ip4[1] && oip[2] == ip4[2] {
			return true
		}
	}
	return st != nil && st.Director != "" && ip4.IsPrivate()
}

// currentTarget is where a browser opens the app now, by the same rule as
// Open: its own address on a reachable network and the container port it
// answers on there, else "" for the address, which is this host's and
// which only a browser knows, and the port its page is published on
// (x-fjord.web_port, or container port when host-networked). A port of 0
// means nothing is known: a stack still coming up, or one with no page.
func currentTarget(st *stack.Stack, views []serviceView, svc string, port int, reachable func(string) bool) (string, int) {
	if svc != "" {
		for _, v := range views {
			if v.Name == svc {
				if addr := linkHost([]serviceView{v}, reachable); addr != "" {
					if cport := serviceContainerPort(st, svc, port); cport > 0 {
						return addr, cport
					}
					return addr, port
				}
				return "", serviceHostPort(st, svc)
			}
		}
		return "", 0
	}
	if addr := linkHost(views, reachable); addr != "" {
		if cport := containerWebPort(st); cport > 0 {
			return addr, cport
		}
		return addr, port
	}
	return "", hostWebPort(st)
}

func serviceContainerPort(st *stack.Stack, svcName string, curPort int) int {
	web := webPortHint(st)
	for _, svc := range composepkg.ParseServices(st.Compose, st.EnvMap()) {
		if svc.Name != svcName {
			continue
		}
		ports := append(append([]composepkg.PortMap{}, svc.Ports...), svc.Stashed...)
		for _, m := range ports {
			if web > 0 && m.Host == web && m.Container > 0 {
				return m.Container
			}
		}
		for _, m := range ports {
			if curPort > 0 && m.Host == curPort && m.Container > 0 {
				return m.Container
			}
		}
		cport := 0
		for _, m := range ports {
			if m.Container <= 0 {
				continue
			}
			if cport == 0 {
				cport = m.Container
			} else if cport != m.Container {
				return 0
			}
		}
		return cport
	}
	return 0
}

func serviceHostPort(st *stack.Stack, svcName string) int {
	web := webPortHint(st)
	for _, svc := range composepkg.ParseServices(st.Compose, st.EnvMap()) {
		if svc.Name != svcName {
			continue
		}
		if svc.NetworkHost {
			for _, m := range svc.Stashed {
				if web > 0 && m.Host == web && m.Container > 0 {
					return m.Container
				}
			}
			if len(svc.Stashed) == 1 && svc.Stashed[0].Container > 0 {
				return svc.Stashed[0].Container
			}
			return web
		}
		for _, m := range svc.Ports {
			if web > 0 && m.Host == web {
				return m.Host
			}
		}
		if len(svc.Ports) == 1 && svc.Ports[0].Host > 0 {
			return svc.Ports[0].Host
		}
		return 0
	}
	return 0
}

func webPortService(st *stack.Stack) string {
	web := webPortHint(st)
	if web == 0 {
		return ""
	}
	for _, svc := range composepkg.ParseServices(st.Compose, st.EnvMap()) {
		for _, m := range append(append([]composepkg.PortMap{}, svc.Ports...), svc.Stashed...) {
			if m.Host == web && m.Container > 0 {
				return svc.Name
			}
		}
	}
	return ""
}

func directorFallbacks(st *stack.Stack, views []serviceView, svc string) []targetCandidate {
	if st == nil || strings.TrimSpace(st.Director) == "" {
		return nil
	}
	var cport int
	targetSvc := svc
	if targetSvc != "" {
		cport = serviceContainerPort(st, targetSvc, 0)
	} else {
		cport = containerWebPort(st)
		targetSvc = webPortService(st)
	}
	if cport <= 0 {
		return nil
	}
	var out []targetCandidate
	seen := map[string]bool{}
	addIPs := func(v serviceView) {
		if v.HostNet || v.NoNet {
			return
		}
		var raw []string
		if v.Address != "" {
			raw = append(raw, v.Address)
		}
		for _, ip := range v.Live {
			if ip != "" {
				raw = append(raw, ip)
			}
		}
		for _, a := range raw {
			ip := net.ParseIP(a)
			if ip == nil || ip.To4() == nil || ip.IsLoopback() {
				continue
			}
			s := ip.String()
			if !seen[s] {
				seen[s] = true
				out = append(out, targetCandidate{Address: s, Port: cport})
			}
		}
	}
	for _, v := range views {
		if targetSvc != "" && v.Name == targetSvc {
			addIPs(v)
		}
	}
	if svc == "" && len(out) == 0 {
		for _, v := range views {
			addIPs(v)
		}
	}
	return out
}

// wantsOwnOrigin is the stack's x-fjord own_origin: its app checks Origin
// and Referer against its own address (UniFi), so a names provider should
// send them as that. See docs/names-provider.md.
func wantsOwnOrigin(st *stack.Stack) bool {
	var x struct {
		XFjord struct {
			OwnOrigin bool `yaml:"own_origin"`
		} `yaml:"x-fjord"`
	}
	return yaml.Unmarshal([]byte(st.Compose), &x) == nil && x.XFjord.OwnOrigin
}

// webPortHint is the port the stack's page is published on, from
// x-fjord.web_port resolved through .env; 0 when the stack says nothing.
func webPortHint(st *stack.Stack) int {
	var x struct {
		XFjord struct {
			WebPort string `yaml:"web_port"`
		} `yaml:"x-fjord"`
	}
	if yaml.Unmarshal([]byte(st.Compose), &x) != nil {
		return 0
	}
	n, err := strconv.Atoi(fillVar(x.XFjord.WebPort, st.EnvMap()))
	if err != nil || n <= 0 || n > 65535 {
		return 0
	}
	return n
}
