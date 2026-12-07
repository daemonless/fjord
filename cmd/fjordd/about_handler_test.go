package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDirectHostForRequest(t *testing.T) {
	oldHostIPs := hostIPv4sFn
	oldLookup := lookupHostIPsFn
	oldResolv := readResolvConfFn
	t.Cleanup(func() {
		hostIPv4sFn = oldHostIPs
		lookupHostIPsFn = oldLookup
		readResolvConfFn = oldResolv
	})

	hostIPv4sFn = func() []string { return []string{"192.168.86.222"} }
	readResolvConfFn = func() string { return "search lan\n" }
	lookupHostIPsFn = func(_ context.Context, host string) ([]net.IP, error) {
		switch host {
		case "fjord-install-freebsd15-fresh.lan":
			return []net.IP{net.ParseIP("192.168.86.222")}, nil
		case "fjord-install-freebsd15-fresh.testbench.ahze.net":
			// Off-host reverse proxy on neptune (.202) forwarding to .222:3567.
			return []net.IP{net.ParseIP("192.168.86.202")}, nil
		case "samehost-proxy.testbench.ahze.net":
			return []net.IP{net.ParseIP("192.168.86.222")}, nil
		default:
			return nil, errors.New("nxdomain")
		}
	}

	reqWithLocal := func(hostHeader, localIP string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "http://"+hostHeader+"/api/about", nil)
		r.Host = hostHeader
		if localIP != "" {
			ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{
				IP:   net.ParseIP(localIP),
				Port: 3567,
			})
			r = r.WithContext(ctx)
		}
		return r
	}

	// 1. Direct IP or localhost or .lan resolving to this host returns "" (keep location.hostname).
	for _, h := range []string{
		"192.168.86.222:3567",
		"localhost:3567",
		"127.0.0.1:3567",
		"fjord-install-freebsd15-fresh.lan:3567",
		"fjord-install-freebsd15-fresh.local:3567",
		"fjord-install-freebsd15-fresh:3567",
		"samehost-proxy.testbench.ahze.net",
	} {
		if got := directHostForRequest(reqWithLocal(h, "192.168.86.222"), "fjord-install-freebsd15-fresh"); got != "" {
			t.Errorf("directHostForRequest(%q) = %q, want empty", h, got)
		}
	}

	// 2. Off-host reverse proxy resolving to 192.168.86.202 returns this host's socket IP 192.168.86.222.
	got := directHostForRequest(
		reqWithLocal("fjord-install-freebsd15-fresh.testbench.ahze.net", "192.168.86.222"),
		"fjord-install-freebsd15-fresh",
	)
	if got != "192.168.86.222" {
		t.Fatalf("off-host proxy directHost = %q, want 192.168.86.222", got)
	}

	// 3. Unresolvable external proxy/tunnel domain returns this host's IP.
	gotTunnel := directHostForRequest(
		reqWithLocal("fjord.example-tunnel.invalid", "192.168.86.222"),
		"fjord-install-freebsd15-fresh",
	)
	if gotTunnel != "192.168.86.222" {
		t.Fatalf("external tunnel directHost = %q, want 192.168.86.222", gotTunnel)
	}
}
