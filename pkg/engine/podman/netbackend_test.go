package podman

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
)

// backendServer is a libpod API that reports one network backend, or fails
// while *name is empty.
func backendServer(t *testing.T, name *string) *Backend {
	t.Helper()
	t.Cleanup(hostnet.UseConflists(t.TempDir()))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v4.0.0/libpod/info" || *name == "" {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"host":{"networkBackend":"` + *name + `"}}`))
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return &Backend{http: &http.Client{Timeout: time.Second, Transport: &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) { return u, nil },
	}}}
}

func TestNetworkBackend(t *testing.T) {
	ctx := context.Background()
	name := ""
	b := backendServer(t, &name)
	if got := b.networkBackend(ctx); got != defaultBackend() {
		t.Errorf("podman silent: %q, want the default %q", got, defaultBackend())
	}

	name = backendNetavark
	if got := b.networkBackend(ctx); got != backendNetavark {
		t.Errorf("got %q", got)
	}
	if !b.reportsAddresses(ctx) {
		t.Error("netavark reports addresses")
	}
	if b.lanByPlugin() {
		t.Error("no epair conflists under netavark")
	}
	if got := b.NetworkKinds(); len(got) == 0 || got[len(got)-1].ID != "nat" {
		t.Errorf("kinds: %+v", got)
	}
	if runtime.GOOS == "freebsd" {
		origDHCP := netavarkDHCPProxyActiveFn
		t.Cleanup(func() { netavarkDHCPProxyActiveFn = origDHCP })

		netavarkDHCPProxyActiveFn = func() bool { return true }
		k := b.NetworkKinds()
		if len(k) != 2 || k[0].ID != "lan" || !k[0].SupportsDHCP || b.networkNote() != "" {
			t.Errorf("FreeBSD netavark (DHCP socket on) offers %+v, note %q", k, b.networkNote())
		}

		netavarkDHCPProxyActiveFn = func() bool { return false }
		k = b.NetworkKinds()
		if len(k) != 2 || k[0].ID != "lan" || k[0].SupportsDHCP || k[0].AddressNote == "" {
			t.Errorf("FreeBSD netavark (DHCP socket off) offers %+v", k)
		}
		if _, err := b.createLANNetavark(ctx, engine.NetworkSpec{Name: "lan86", Parent: "lanbridge", AddressSource: "dhcp"}, "", ""); err == nil {
			t.Errorf("expected createLANNetavark to refuse DHCP when nv-proxy.sock is missing")
		}
	}

	// The answer is kept while it is fresh, and stands while podman is down.
	name = backendCNI
	if got := b.networkBackend(ctx); got != backendNetavark {
		t.Errorf("asked again inside the max age: %q", got)
	}
	b.net.asked = time.Now().Add(-2 * backendMaxAge)
	name = ""
	if got := b.networkBackend(ctx); got != backendNetavark {
		t.Errorf("podman down: %q, want the last answer", got)
	}
	name = backendCNI
	if got := b.networkBackend(ctx); got != backendCNI {
		t.Errorf("after the max age: %q", got)
	}
	if runtime.GOOS != "linux" && b.reportsAddresses(ctx) {
		t.Error("CNI off Linux does not report addresses")
	}

	// A restart of podman's service is when the answer changes: asked again
	// at once, not when the last answer has aged out.
	name = backendNetavark
	ForgetNetworkBackend()
	if got := b.networkBackend(ctx); got != backendNetavark {
		t.Errorf("after ForgetNetworkBackend: %q", got)
	}
}

// Only containers on a network podman answers names on are restarted when
// its DNS server moves: not the default network's, not a --disable-dns one's.
func TestDNSContainers(t *testing.T) {
	dns := map[string]bool{"app_default": true, "priv": true, "podman": false, "quiet": false}
	got := dnsContainers(dns, []ctNets{
		{"web", []string{"app_default"}},
		{"db", []string{"quiet", "priv"}},
		{"lone", []string{"podman"}},
		{"mute", []string{"quiet"}},
		{"host", nil},
	})
	if len(got) != 2 || got[0] != "db" || got[1] != "web" {
		t.Errorf("got %v, want [db web]", got)
	}
}

func TestNotIn(t *testing.T) {
	got := notIn([]string{"a_web_1", "b_other_1", "a_probe_1"}, map[string]bool{"a_web_1": true, "a_probe_1": true})
	if len(got) != 1 || got[0] != "b_other_1" {
		t.Errorf("got %v", got)
	}
	if got := notIn([]string{"a_web_1"}, map[string]bool{"a_web_1": true}); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}
