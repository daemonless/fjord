package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// Pre-auth hardening. fjordd runs as root and has no login yet, so the one
// boundary that exists must hold: a web page the operator happens to visit
// must not be able to drive the API. Browsers always send Origin on
// cross-site POSTs and WebSocket upgrades (and Sec-Fetch-Site on modern
// ones), so mutating requests are accepted only when those say same-origin.
// Non-browser clients (curl, scripts) send neither and are unaffected.

// sameOrigin reports whether a request's Origin/Referer, when present, names
// this server. Absent headers pass: that's curl, not a browser.
func sameOrigin(r *http.Request) bool {
	return sameOriginForTLS(r, r.TLS != nil, r.TLS != nil)
}

func normalizeOriginHost(scheme, host string) string {
	h, p, err := net.SplitHostPort(host)
	if err != nil {
		h = strings.Trim(host, "[]")
		p = ""
	} else {
		h = strings.Trim(h, "[]")
	}
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	if p == "" {
		if strings.EqualFold(scheme, "https") {
			p = "443"
		} else if strings.EqualFold(scheme, "http") {
			p = "80"
		}
	}
	if p == "" {
		return h
	}
	return net.JoinHostPort(h, p)
}

func sameOriginForTLS(r *http.Request, overTLS, enforceScheme bool) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	check := func(raw string) bool {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.User != nil {
			return false
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return false
		}
		if enforceScheme && overTLS && scheme != "https" {
			return false
		}
		return normalizeOriginHost(u.Scheme, u.Host) == normalizeOriginHost(u.Scheme, r.Host)
	}
	// "null" is an opaque origin -- a sandboxed iframe, a file:// page, a
	// data: URL -- not an absent one. Falling through to the Referer check
	// (which such a page also omits) reached the "no headers, must be curl"
	// default and let it through.
	if o := r.Header.Get("Origin"); o != "" {
		if o == "null" {
			return false
		}
		return check(o)
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		return check(ref)
	}
	return true
}

// maxBody caps a request body. The largest real one is a stack save
// (compose, .env, director file): kilobytes. Nothing uploads files.
const maxBody = 8 << 20

// guardMutations wraps the API mux: cross-origin mutating requests are
// refused, a request that carries a body must declare it as JSON (a plain
// HTML form can't do that, which is the point), and no body may exceed
// maxBody.
func guardMutations(next http.Handler) http.Handler {
	return guardMutationsWith(nil, next)
}

func guardMutationsWith(overTLSFn func(*http.Request) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if r.ContentLength > maxBody {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			okOrigin := sameOrigin(r)
			if overTLSFn != nil {
				okOrigin = sameOriginForTLS(r, overTLSFn(r), true)
			}
			if !okOrigin {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
			if r.ContentLength != 0 {
				ct := strings.ToLower(r.Header.Get("Content-Type"))
				if !strings.HasPrefix(ct, "application/json") {
					http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// hasControlChars reports whether s carries newlines or other control
// characters -- anything that could break out of a KEY=VALUE line in .env.
func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 && r != '\t' || r == 0x7f {
			return true
		}
	}
	return false
}

// decodeNonNullJSON decodes a JSON request body into dst while rejecting empty
// bodies and top-level JSON null (which encoding/json otherwise treats as a
// no-op into a struct).
func decodeNonNullJSON(r io.Reader, dst any) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return errors.New("JSON object required")
	}
	return json.Unmarshal(trimmed, dst)
}

// DNS rebinding: a page on evil.example points that name at this host, and
// the browser then treats fjord as evil.example -- same origin, so Origin
// and Referer match Host and sameOrigin passes, and reads (.env secrets)
// were never checked at all. Only the Host header gives it away: it still
// says evil.example. So every request must name this host in a way an
// outsider cannot: an IP, localhost, the machine's own name (bare, FQDN,
// .local or under the resolver's search domains), or a name the operator
// listed for a reverse proxy.

// hostChecker reports whether a Host header names this host.
type hostChecker interface {
	allows(host string) bool
}

// hostAllow is the set of names fjord answers to.
type hostAllow map[string]bool

// dynamicHostAllow wraps a static hostAllow with runtime-updated hostnames
// (such as SelfHTTPS.Hostname) without requiring a daemon restart.
type dynamicHostAllow struct {
	mu      sync.RWMutex
	base    hostAllow
	dynamic map[string]bool
}

func newDynamicHostAllow(base hostAllow, initial ...string) *dynamicHostAllow {
	d := &dynamicHostAllow{base: base, dynamic: map[string]bool{}}
	d.setDynamic(initial...)
	return d
}

func normalizeHostHeader(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
}

func (d *dynamicHostAllow) setDynamic(names ...string) {
	if d == nil {
		return
	}
	next := map[string]bool{}
	for _, n := range names {
		if norm := normalizeHostHeader(n); norm != "" {
			next[norm] = true
		}
	}
	d.mu.Lock()
	d.dynamic = next
	d.mu.Unlock()
}

func (d *dynamicHostAllow) allows(host string) bool {
	if d == nil {
		return false
	}
	if d.base.allows(host) {
		return true
	}
	norm := normalizeHostHeader(host)
	if norm == "" {
		return false
	}
	d.mu.RLock()
	ok := d.dynamic[norm]
	d.mu.RUnlock()
	return ok
}

// newHostAllow builds the set from the machine's name, the resolver's search
// domains (resolv.conf: "search" and "domain" lines) and extra, a comma list.
func newHostAllow(hostname, resolvConf, extra string) hostAllow {
	a := hostAllow{"localhost": true}
	add := func(n string) {
		if n = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n)), "."); n != "" {
			a[n] = true
		}
	}
	add(hostname)
	short, _, _ := strings.Cut(strings.ToLower(hostname), ".")
	if short != "" {
		add(short)
		add(short + ".local")
		for _, line := range strings.Split(resolvConf, "\n") {
			f := strings.Fields(line)
			if len(f) > 1 && (f[0] == "search" || f[0] == "domain") {
				for _, d := range f[1:] {
					add(short + "." + d)
				}
			}
		}
	}
	for _, n := range strings.Split(extra, ",") {
		add(n)
	}
	return a
}

// allows reports whether a Host header (port optional) names this host.
func (a hostAllow) allows(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil || strings.HasSuffix(host, ".localhost") {
		return true
	}
	return a[host]
}

// guardHost refuses a request whose Host is not one of ours, saying how to
// allow it. /healthz stays open: it tells nothing, and a reverse proxy's
// health check may use any name.
func guardHost(allow hostChecker, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && !allow.allows(r.Host) {
			name := r.Host
			if h, _, err := net.SplitHostPort(name); err == nil {
				name = h
			}
			http.Error(w, fmt.Sprintf("fjord does not answer to %q. If that is your name for this host, "+
				"start fjordd with --allowed-hosts %s (rc.conf: fjordd_flags=\"--allowed-hosts %s\").", name, name, name),
				http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}
