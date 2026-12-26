//go:build freebsd

package lannet

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAnswersFreeBSDGuards(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, iface, ip string
	}{
		{"empty-iface", "", "198.51.100.2"},
		{"long-iface", "interface-name-too-long", "198.51.100.2"},
		{"missing-iface", "nonexistent99", "198.51.100.2"},
		{"bad-ip", "lo0", "not-an-ip"},
		{"ipv6", "lo0", "2001:db8::1"},
		{"loopback-non-ethernet", "lo0", "127.0.0.1"},
	} {
		if held, checked := Answers(ctx, tc.iface, tc.ip); held || checked {
			t.Errorf("%s: Answers(%q, %q) = (%v, %v), want (false, false)", tc.name, tc.iface, tc.ip, held, checked)
		}
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if held, checked := Answers(cctx, "lo0", "198.51.100.2"); held || checked {
		t.Errorf("cancelled ctx: Answers = (%v, %v), want (false, false)", held, checked)
	}
}

func TestAnswersFreeBSDLiveBridge(t *testing.T) {
	iface := os.Getenv("FJORD_TEST_ARP_IFACE")
	if iface == "" {
		t.Skip("set FJORD_TEST_ARP_IFACE to run live BPF ARP check")
	}
	if !CanCheck() {
		t.Fatal("CanCheck() = false; run as root with /dev/bpf access")
	}
	ctx := context.Background()
	for _, ip := range strings.Split(os.Getenv("FJORD_TEST_ARP_HELD"), ",") {
		ip = strings.TrimSpace(ip)
		if ip == "" {
			continue
		}
		start := time.Now()
		held, checked := Answers(ctx, iface, ip)
		t.Logf("held probe %s on %s: held=%v checked=%v (%s)", ip, iface, held, checked, time.Since(start))
		if !checked || !held {
			t.Fatalf("expected %s on %s to answer ARP: held=%v checked=%v", ip, iface, held, checked)
		}
	}
	if freeIP := strings.TrimSpace(os.Getenv("FJORD_TEST_ARP_FREE")); freeIP != "" {
		start := time.Now()
		held, checked := Answers(ctx, iface, freeIP)
		t.Logf("free probe %s on %s: held=%v checked=%v (%s)", freeIP, iface, held, checked, time.Since(start))
		if !checked || held {
			t.Fatalf("expected %s on %s to be free: held=%v checked=%v", freeIP, iface, held, checked)
		}
	}
}
