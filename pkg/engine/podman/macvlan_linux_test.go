package podman

import (
	"strings"
	"testing"
)

func TestLanKindForDHCPProxyHint(t *testing.T) {
	off := lanKindFor(false)
	if off.SupportsDHCP {
		t.Fatal("expected SupportsDHCP=false when dhcp-proxy is inactive")
	}
	if !strings.Contains(off.AddressNote, "netavark-dhcp-proxy.socket") {
		t.Fatalf("expected dhcp-proxy explanation in AddressNote, got %q", off.AddressNote)
	}
	if off.AddressNoteCheck != "dhcp-proxy" {
		t.Fatalf("AddressNoteCheck = %q, want %q", off.AddressNoteCheck, "dhcp-proxy")
	}

	on := lanKindFor(true)
	if !on.SupportsDHCP {
		t.Fatal("expected SupportsDHCP=true when dhcp-proxy is active")
	}
	if on.AddressNote != "" || on.AddressNoteCheck != "" {
		t.Fatalf("expected empty AddressNote/AddressNoteCheck when DHCP active, got %q / %q", on.AddressNote, on.AddressNoteCheck)
	}
}
