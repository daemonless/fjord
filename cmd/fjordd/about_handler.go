package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/timezone"
)

var (
	lookupHostIPsFn = func(ctx context.Context, host string) ([]net.IP, error) {
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		out := make([]net.IP, 0, len(addrs))
		for _, a := range addrs {
			out = append(out, a.IP)
		}
		return out, nil
	}
	readResolvConfFn = func() string {
		b, _ := os.ReadFile("/etc/resolv.conf")
		return string(b)
	}
)

func isContainerBridgeIface(name string) bool {
	for _, p := range []string{"lo", "podman", "cni-", "docker", "veth", "epair", "vnet", "aj"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func preferredHostIPv4() string {
	if ifaces, err := net.Interfaces(); err == nil {
		for _, ifc := range ifaces {
			if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || isContainerBridgeIface(ifc.Name) {
				continue
			}
			addrs, err := ifc.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil && !ipnet.IP.IsLoopback() {
					return ipnet.IP.String()
				}
			}
		}
	}
	if ips := hostIPv4sFn(); len(ips) > 0 {
		return ips[0]
	}
	return ""
}

func socketLocalIPv4(r *http.Request) string {
	if r == nil {
		return ""
	}
	addr, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if addr == nil {
		return ""
	}
	var ip net.IP
	switch v := addr.(type) {
	case *net.TCPAddr:
		ip = v.IP
	default:
		if h, _, err := net.SplitHostPort(addr.String()); err == nil {
			ip = net.ParseIP(strings.Trim(h, "[]"))
		}
	}
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return ""
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ""
}

func ownHostIPSet(r *http.Request) map[string]bool {
	own := map[string]bool{}
	for _, s := range hostIPv4sFn() {
		if s != "" {
			own[s] = true
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
				own[ipnet.IP.String()] = true
			}
		}
	}
	if lip := socketLocalIPv4(r); lip != "" {
		own[lip] = true
	}
	return own
}

// directHostForRequest returns this machine's reachable IPv4 address when the
// browser reached fjord through a hostname on another machine (such as an
// off-host reverse proxy), so direct published-port Open links point to this
// host rather than the proxy. Returns "" when r.Host already addresses this
// machine directly.
func directHostForRequest(r *http.Request, hostname string) string {
	if r == nil {
		return ""
	}
	reqHost := r.Host
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		reqHost = h
	}
	reqHost = strings.TrimSuffix(strings.ToLower(strings.Trim(reqHost, "[]")), ".")
	if reqHost == "" || reqHost == "localhost" || strings.HasSuffix(reqHost, ".localhost") || strings.HasSuffix(reqHost, ".local") {
		return ""
	}
	if net.ParseIP(reqHost) != nil {
		return ""
	}

	own := ownHostIPSet(r)
	ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
	defer cancel()
	if ips, err := lookupHostIPsFn(ctx, reqHost); err == nil && len(ips) > 0 {
		for _, ip := range ips {
			if ip.IsLoopback() || own[ip.String()] {
				return ""
			}
		}
		if lip := socketLocalIPv4(r); lip != "" {
			return lip
		}
		return preferredHostIPv4()
	}

	// Unresolvable locally (e.g. client /etc/hosts bare name vs external tunnel domain):
	// keep bare/search names that belong to this host; fall back to host IP for proxy names.
	if newHostAllow(hostname, readResolvConfFn(), "").allows(reqHost) {
		return ""
	}
	if lip := socketLocalIPv4(r); lip != "" {
		return lip
	}
	return preferredHostIPv4()
}

// handleHealthz is an unauthenticated liveness probe for reverse proxies,
// container healthchecks, and the rc "status" command. Deliberately trivial --
// no engine detection, no auth -- so it answers whenever the daemon is up.
func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version})
}

// handleAbout reports the daemon's identity and effective configuration --
// the read-only truth behind the Settings page. Configuration is env-driven
// (rc.conf on FreeBSD), so the UI displays it rather than edits it.
func (s *server) handleAbout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	host, _ := os.Hostname()
	resp := map[string]any{
		"version":      version,
		"hostname":     strings.SplitN(host, ".", 2)[0], // short name: the browser tab reads "fjord - saturn"
		"engine":       s.defaultEngine(),
		"os":           runtime.GOOS,
		"arch":         runtime.GOARCH, // OCI spelling (amd64, arm64); the store hides apps not built for it
		"fjordRoot":    s.fjordRoot,
		"stacksDir":    s.stacksDir,
		"catalogs":     len(s.cat.Sources()), // refreshable sources; 0 = local seed only (or none)
		"mode":         doctor.Mode(),        // "host" | "container": gates the file browser
		"listen":       s.listenAddr,
		"timezone":     s.effectiveTimezone(),
		"hostTimezone": timezone.DetectHost(),
	}
	if direct := directHostForRequest(r, host); direct != "" {
		resp["directHost"] = direct
	}
	json.NewEncoder(w).Encode(resp)
}
