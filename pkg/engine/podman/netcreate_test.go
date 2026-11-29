package podman

import (
	"slices"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
)

func TestNATCreateArgs(t *testing.T) {
	args, err := natCreateArgs(engine.NetworkSpec{
		Name:       "priv",
		Subnet:     "10.100.0.0/24",
		Gateway:    "10.100.0.1",
		RangeStart: "10.100.0.50",
		RangeEnd:   "10.100.0.100",
		Subnet6:    "fd00:100::/64",
		Gateway6:   "fd00:100::1",
		MTU:        1450,
	})
	if err != nil {
		t.Fatalf("natCreateArgs unexpected error: %v", err)
	}
	want := []string{
		"network", "create",
		"--subnet", "10.100.0.0/24",
		"--gateway", "10.100.0.1",
		"--ip-range", "10.100.0.50-10.100.0.100",
		"--ipv6", "--subnet", "fd00:100::/64",
		"--gateway", "fd00:100::1",
		"--opt", "mtu=1450",
		"priv",
	}
	if !slices.Equal(args, want) {
		t.Errorf("natCreateArgs = %v, want %v", args, want)
	}

	invalid := []struct {
		name string
		spec engine.NetworkSpec
		want string
	}{
		{
			name: "half-range",
			spec: engine.NetworkSpec{Name: "priv", Subnet: "10.100.0.0/24", RangeStart: "10.100.0.50"},
			want: "both ends",
		},
		{
			name: "range-outside-subnet",
			spec: engine.NetworkSpec{Name: "priv", Subnet: "10.100.0.0/24", RangeStart: "192.168.1.10", RangeEnd: "192.168.1.20"},
			want: "not inside",
		},
		{
			name: "gateway6-without-subnet6",
			spec: engine.NetworkSpec{Name: "priv", Gateway6: "fd00:100::1"},
			want: "requires an IPv6 subnet",
		},
		{
			name: "non-private-subnet",
			spec: engine.NetworkSpec{Name: "priv", Subnet: "8.8.8.0/24"},
			want: "not a private range",
		},
	}
	for _, tc := range invalid {
		if _, err := natCreateArgs(tc.spec); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got err=%v, want substring %q", tc.name, err, tc.want)
		}
	}
}
