package lannet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
)

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }

func TestEditPoolSafeFieldsAndValidation(t *testing.T) {
	dir := t.TempDir()
	restore := hostnet.UseConflists(dir)
	defer restore()

	raw, err := Conflist(engine.NetworkSpec{
		Name:          "lan",
		Parent:        "lanbridge",
		AddressSource: "pool",
		Subnet:        "192.168.4.0/24",
		Gateway:       "192.168.4.1",
		RangeStart:    "192.168.4.200",
		RangeEnd:      "192.168.4.250",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Add a second plugin to verify Edit preserves extra plugins.
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["plugins"] = append(doc["plugins"].([]any), map[string]any{"type": "dnsname"})
	seeded, _ := json.MarshalIndent(doc, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "lan.conflist"), seeded, 0o644); err != nil {
		t.Fatal(err)
	}

	// Update range, MTU, and IPv6 segment in one edit.
	if err := Edit("lan", EditPatch{
		RangeStart: strPtr("192.168.4.150"),
		RangeEnd:   strPtr("192.168.4.240"),
		MTU:        intPtr(1500),
		Subnet6:    strPtr("fd00:4::/64"),
		Gateway6:   strPtr("fd00:4::1"),
	}); err != nil {
		t.Fatalf("Edit failed: %v", err)
	}
	got, ok := hostnet.Get("lan")
	if !ok {
		t.Fatal("hostnet.Get failed after Edit")
	}
	if got.RangeStart != "192.168.4.150" || got.RangeEnd != "192.168.4.240" || got.MTU != 1500 || got.Subnet6 != "fd00:4::/64" || got.Gateway6 != "fd00:4::1" {
		t.Fatalf("unexpected edited network: %+v", got)
	}
	// Verify extra plugin survived.
	afterRaw, _ := os.ReadFile(filepath.Join(dir, "lan.conflist"))
	if !strings.Contains(string(afterRaw), `"dnsname"`) {
		t.Fatalf("expected extra plugin dnsname to be preserved:\n%s", afterRaw)
	}

	// Reject inverted range.
	if err := Edit("lan", EditPatch{
		RangeStart: strPtr("192.168.4.240"),
		RangeEnd:   strPtr("192.168.4.100"),
	}); err == nil || !strings.Contains(err.Error(), "must not be after") {
		t.Fatalf("expected inverted range error, got %v", err)
	}

	// Reject invalid MTU.
	if err := Edit("lan", EditPatch{MTU: intPtr(100)}); err == nil || !strings.Contains(err.Error(), "MTU") {
		t.Fatalf("expected invalid MTU error, got %v", err)
	}

	// Remove IPv6 cleanly.
	if err := Edit("lan", EditPatch{Subnet6: strPtr("")}); err != nil {
		t.Fatalf("remove IPv6 failed: %v", err)
	}
	got2, _ := hostnet.Get("lan")
	if got2.Subnet6 != "" || got2.Gateway6 != "" {
		t.Fatalf("expected IPv6 cleared, got %+v", got2)
	}
}

func TestEditDHCPSegment(t *testing.T) {
	dir := t.TempDir()
	restore := hostnet.UseConflists(dir)
	defer restore()

	raw, err := Conflist(engine.NetworkSpec{
		Name:          "landhcp",
		Parent:        "lanbridge",
		AddressSource: "dhcp",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "landhcp.conflist"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Edit("landhcp", EditPatch{
		Subnet:  strPtr("192.168.86.0/24"),
		Gateway: strPtr("192.168.86.1"),
		MTU:     intPtr(1500),
	}); err != nil {
		t.Fatalf("Edit DHCP segment failed: %v", err)
	}
	got, ok := hostnet.Get("landhcp")
	if !ok || !got.DHCP || got.Subnet != "192.168.86.0/24" || got.Gateway != "192.168.86.1" || got.MTU != 1500 {
		t.Fatalf("unexpected DHCP network after edit: %+v", got)
	}
}

func TestValidateNATSpec(t *testing.T) {
	valid := []struct {
		name string
		spec engine.NetworkSpec
	}{
		{
			name: "bare-name",
			spec: engine.NetworkSpec{Name: "priv1"},
		},
		{
			name: "v4-gateway-range-mtu",
			spec: engine.NetworkSpec{
				Name:       "priv2",
				Subnet:     "10.100.0.0/24",
				Gateway:    "10.100.0.1",
				RangeStart: "10.100.0.50",
				RangeEnd:   "10.100.0.100",
				MTU:        1500,
			},
		},
		{
			name: "dual-stack",
			spec: engine.NetworkSpec{
				Name:     "priv3",
				Subnet:   "172.20.0.0/24",
				Gateway:  "172.20.0.1",
				Subnet6:  "fd00:20::/64",
				Gateway6: "fd00:20::1",
			},
		},
	}
	for _, tc := range valid {
		if err := ValidateNATSpec(tc.spec); err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
	}

	invalid := []struct {
		name string
		spec engine.NetworkSpec
		want string
	}{
		{
			name: "bad-name",
			spec: engine.NetworkSpec{Name: "bad name"},
			want: "invalid network name",
		},
		{
			name: "non-private-subnet",
			spec: engine.NetworkSpec{Name: "priv", Subnet: "8.8.8.0/24"},
			want: "not a private range",
		},
		{
			name: "v6-in-v4-subnet",
			spec: engine.NetworkSpec{Name: "priv", Subnet: "fd00:10::/64"},
			want: "invalid subnet",
		},
		{
			name: "gateway-without-subnet",
			spec: engine.NetworkSpec{Name: "priv", Gateway: "10.100.0.1"},
			want: "requires a subnet",
		},
		{
			name: "gateway-outside-subnet",
			spec: engine.NetworkSpec{Name: "priv", Subnet: "10.100.0.0/24", Gateway: "10.100.1.1"},
			want: "not inside",
		},
		{
			name: "half-range",
			spec: engine.NetworkSpec{Name: "priv", Subnet: "10.100.0.0/24", RangeStart: "10.100.0.10"},
			want: "both ends",
		},
		{
			name: "range-without-subnet",
			spec: engine.NetworkSpec{Name: "priv", RangeStart: "10.100.0.10", RangeEnd: "10.100.0.20"},
			want: "give a subnet",
		},
		{
			name: "reversed-range",
			spec: engine.NetworkSpec{Name: "priv", Subnet: "10.100.0.0/24", RangeStart: "10.100.0.50", RangeEnd: "10.100.0.10"},
			want: "must not be after",
		},
		{
			name: "range-outside-subnet",
			spec: engine.NetworkSpec{Name: "priv", Subnet: "10.100.0.0/24", RangeStart: "10.100.1.10", RangeEnd: "10.100.1.20"},
			want: "not inside",
		},
		{
			name: "gateway6-without-subnet6",
			spec: engine.NetworkSpec{Name: "priv", Gateway6: "fd00:20::1"},
			want: "requires an IPv6 subnet",
		},
		{
			name: "bad-subnet6",
			spec: engine.NetworkSpec{Name: "priv", Subnet6: "10.100.0.0/24"},
			want: "invalid IPv6 subnet",
		},
		{
			name: "mtu-too-low",
			spec: engine.NetworkSpec{Name: "priv", MTU: 100},
			want: "invalid MTU",
		},
		{
			name: "mtu-too-high",
			spec: engine.NetworkSpec{Name: "priv", MTU: 12000},
			want: "invalid MTU",
		},
	}
	for _, tc := range invalid {
		err := ValidateNATSpec(tc.spec)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got err=%v, want substring %q", tc.name, err, tc.want)
		}
	}
}
