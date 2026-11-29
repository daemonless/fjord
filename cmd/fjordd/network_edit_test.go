package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/lannet"
	"github.com/daemonless/fjord/pkg/stack"
)

func seedConflist(t *testing.T, dir string, spec engine.NetworkSpec) {
	t.Helper()
	raw, err := lannet.Conflist(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, spec.Name+".conflist"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEditNetworkSafetyGuards(t *testing.T) {
	conflistDir := t.TempDir()
	restore := hostnet.UseConflists(conflistDir)
	defer restore()

	seedConflist(t, conflistDir, engine.NetworkSpec{
		Name:          "lan",
		Parent:        "lanbridge",
		AddressSource: "pool",
		Subnet:        "192.168.4.0/24",
		Gateway:       "192.168.4.1",
		RangeStart:    "192.168.4.200",
		RangeEnd:      "192.168.4.250",
		Subnet6:       "fd00:4::/64",
		Gateway6:      "fd00:4::1",
	})

	mgr := stack.NewManager(t.TempDir())
	// Save a stack attached to "lan" with pinned IPv4 and IPv6 addresses.
	compose := `services:
  web:
    image: nginx:latest
    networks:
      lan:
        ipv4_address: 192.168.4.50
        ipv6_address: fd00:4::50
networks:
  lan:
    external: true
`
	if err := mgr.Save(&stack.Stack{Name: "radarr", Compose: compose}); err != nil {
		t.Fatal(err)
	}
	s := &server{manager: mgr, live: newLiveStatus()}

	put := func(body map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "/api/networks/lan", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		s.handleNetworkDelete(rec, req)
		return rec
	}

	// 1. Changing IPv4 subnet while attached -> 409 Conflict.
	if rec := put(map[string]any{"subnet": "192.168.5.0/24", "gateway": "192.168.5.1"}); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for IPv4 subnet change while attached, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Changing parent bridge while attached -> 409 Conflict.
	if rec := put(map[string]any{"parent": "lanbridge2"}); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for bridge change while attached, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Changing address mode while attached -> 409 Conflict.
	if rec := put(map[string]any{"addressSource": "dhcp"}); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for mode change while attached, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Removing IPv6 while radarr has a pinned IPv6 -> 409 Conflict naming radarr.
	if rec := put(map[string]any{"subnet6": ""}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "radarr") {
		t.Fatalf("expected 409 naming radarr when removing IPv6, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Setting IPv4 gateway to radarr's pinned IP -> 409 Conflict naming radarr.
	if rec := put(map[string]any{"gateway": "192.168.4.50"}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "radarr") {
		t.Fatalf("expected 409 naming radarr for gateway collision, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. Safe edit while attached (pool range + MTU) -> 200 OK.
	if rec := put(map[string]any{"rangeStart": "192.168.4.180", "rangeEnd": "192.168.4.240", "mtu": 1500}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for safe range/MTU edit, got %d: %s", rec.Code, rec.Body.String())
	}
	got, _ := hostnet.Get("lan")
	if got.RangeStart != "192.168.4.180" || got.RangeEnd != "192.168.4.240" || got.MTU != 1500 {
		t.Fatalf("unexpected network after safe edit: %+v", got)
	}

	// 7. Once stack is deleted (idle), full edit (new IPv4 subnet + gateway + parent) succeeds.
	if err := mgr.Delete("radarr"); err != nil {
		t.Fatal(err)
	}
	if rec := put(map[string]any{
		"parent":     "lanbridge2",
		"subnet":     "192.168.5.0/24",
		"gateway":    "192.168.5.1",
		"rangeStart": "192.168.5.100",
		"rangeEnd":   "192.168.5.200",
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for full edit when idle, got %d: %s", rec.Code, rec.Body.String())
	}
	got2, _ := hostnet.Get("lan")
	if got2.Bridge != "lanbridge2" || got2.Subnet != "192.168.5.0/24" || got2.Gateway != "192.168.5.1" {
		t.Fatalf("unexpected network after idle full edit: %+v", got2)
	}
}

func TestDecorateNetworksUsersAndEditable(t *testing.T) {
	conflistDir := t.TempDir()
	restore := hostnet.UseConflists(conflistDir)
	defer restore()

	seedConflist(t, conflistDir, engine.NetworkSpec{
		Name:          "lan",
		Parent:        "lanbridge",
		AddressSource: "pool",
		Subnet:        "192.168.4.0/24",
		Gateway:       "192.168.4.1",
		RangeStart:    "192.168.4.200",
		RangeEnd:      "192.168.4.250",
		MTU:           1500,
	})
	seedConflist(t, conflistDir, engine.NetworkSpec{
		Name:          "idle",
		Parent:        "lanbridge",
		AddressSource: "dhcp",
	})

	mgr := stack.NewManager(t.TempDir())
	compose := `services:
  radarr:
    image: ghcr.io/daemonless/radarr:latest
    networks:
      lan:
        ipv4_address: 192.168.4.55
networks:
  lan:
    external: true
`
	if err := mgr.Save(&stack.Stack{Name: "radarr", Compose: compose}); err != nil {
		t.Fatal(err)
	}
	live := newLiveStatus()
	live.last["radarr"] = knownStatus{
		status: engine.StackStatus{
			State: "running",
			Containers: []engine.ContainerStatus{
				{Name: "radarr_radarr_1", State: "running", Addresses: map[string]string{"lan": "192.168.4.55"}},
			},
		},
	}
	s := &server{manager: mgr, live: live}

	nets := s.decorateNetworks(context.Background(), nil, []engine.Network{
		{Name: "lan", Driver: "epair", Subnet: "192.168.4.0/24", Gateway: "192.168.4.1", UsedBy: []string{"radarr_radarr_1", "external_box"}},
		{Name: "idle", Driver: "epair"},
	})

	if nets[0].Editable != "safe" || nets[0].RangeStart != "192.168.4.200" || nets[0].MTU != 1500 {
		t.Fatalf("unexpected decorated lan: %+v", nets[0])
	}
	if len(nets[0].Users) != 2 {
		t.Fatalf("expected 2 deduplicated users (radarr + external_box), got %+v", nets[0].Users)
	}
	if nets[0].Users[0].Container != "external_box" || nets[0].Users[1].Stack != "radarr" || nets[0].Users[1].IP != "192.168.4.55" || !nets[0].Users[1].Pinned || !nets[0].Users[1].Running {
		t.Fatalf("unexpected users ordering/fields: %+v", nets[0].Users)
	}
	if nets[1].Editable != "full" {
		t.Fatalf("expected idle network editable=full, got %q", nets[1].Editable)
	}
}

type fakeNetBackend struct {
	engine.Backend
	removed []string
	created []engine.NetworkSpec
}

func (f *fakeNetBackend) Networks(context.Context) ([]engine.Network, error) { return nil, nil }
func (f *fakeNetBackend) NetworkParents(context.Context) ([]engine.NetworkParent, error) {
	return nil, nil
}
func (f *fakeNetBackend) RemoveNetwork(_ context.Context, name string, _ bool) error {
	f.removed = append(f.removed, name)
	return nil
}
func (f *fakeNetBackend) CreateNetwork(_ context.Context, spec engine.NetworkSpec) (engine.Network, error) {
	f.created = append(f.created, spec)
	return engine.Network{Name: spec.Name, Driver: "macvlan", Subnet: spec.Subnet, Gateway: spec.Gateway}, nil
}

func TestEditNetworkNetavarkJSON(t *testing.T) {
	dir := t.TempDir()
	restore := hostnet.UseNetavark(dir)
	defer restore()

	raw := `{
  "name": "lan86",
  "driver": "macvlan",
  "network_interface": "enp0s3",
  "subnets": [{"subnet": "192.168.86.0/24", "gateway": "192.168.86.1", "lease_range": {"start_ip": "192.168.86.241", "end_ip": "192.168.86.245"}}],
  "ipam_options": {"driver": "host-local"}
}`
	if err := os.WriteFile(filepath.Join(dir, "lan86.json"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	if hostnet.HasLiveConflist("lan86") {
		t.Fatal("HasLiveConflist must be false for netavark .json networks")
	}

	mgr := stack.NewManager(t.TempDir())
	compose := "services:\n  app:\n    image: nginx\n    networks:\n      lan86:\n        ipv4_address: 192.168.86.246\nnetworks:\n  lan86:\n    external: true\n"
	if err := mgr.Save(&stack.Stack{Name: "demo", Compose: compose}); err != nil {
		t.Fatal(err)
	}
	be := &fakeNetBackend{}
	s := &server{
		manager:   mgr,
		live:      newLiveStatus(),
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": be},
	}

	// Attached netavark network must report editable="locked" and refuse edits with 409.
	decorated := s.decorateNetworks(context.Background(), be, []engine.Network{
		{Name: "lan86", Driver: "macvlan", UsedBy: []string{"demo"}},
	})
	if decorated[0].Editable != "locked" {
		t.Fatalf("expected locked for attached netavark network, got %q", decorated[0].Editable)
	}
	b, _ := json.Marshal(map[string]any{"mtu": 1450})
	req := httptest.NewRequest(http.MethodPut, "/api/networks/lan86", bytes.NewReader(b))
	rec := httptest.NewRecorder()
	s.handleNetworkDelete(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for attached netavark edit, got %d: %s", rec.Code, rec.Body.String())
	}

	// Once idle, netavark edit removes and recreates cleanly via the backend.
	if err := mgr.Delete("demo"); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(map[string]any{"rangeEnd": "192.168.86.244", "mtu": 1450})
	req = httptest.NewRequest(http.MethodPut, "/api/networks/lan86", bytes.NewReader(b))
	rec = httptest.NewRecorder()
	s.handleNetworkDelete(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for idle netavark edit, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(be.removed) != 1 || be.removed[0] != "lan86" || len(be.created) != 1 || be.created[0].MTU != 1450 || be.created[0].RangeEnd != "192.168.86.244" {
		t.Fatalf("expected remove+create on backend, got removed=%v created=%+v", be.removed, be.created)
	}
}

func TestEditNetworkNATBridgeNetavarkAndCNI(t *testing.T) {
	// 1. Netavark NAT bridge network must edit and recreate as Kind="nat" with empty Parent.
	nvDir := t.TempDir()
	restoreNV := hostnet.UseNetavark(nvDir)
	nvRaw := `{
  "name": "privnet",
  "driver": "bridge",
  "network_interface": "podman1",
  "subnets": [{"subnet": "10.98.77.0/24", "gateway": "10.98.77.1"}],
  "ipam_options": {"driver": "host-local"}
}`
	if err := os.WriteFile(filepath.Join(nvDir, "privnet.json"), []byte(nvRaw), 0o644); err != nil {
		t.Fatal(err)
	}
	be := &fakeNetBackend{}
	s := &server{
		manager:   stack.NewManager(t.TempDir()),
		live:      newLiveStatus(),
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": be},
	}
	b, _ := json.Marshal(map[string]any{"mtu": 1440})
	req := httptest.NewRequest(http.MethodPut, "/api/networks/privnet", bytes.NewReader(b))
	rec := httptest.NewRecorder()
	s.handleNetworkDelete(rec, req)
	restoreNV()
	if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
		t.Fatalf("expected 200/204 for idle Netavark NAT edit, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(be.created) != 1 || be.created[0].Kind != "nat" || be.created[0].Parent != "" || be.created[0].MTU != 1440 {
		t.Fatalf("expected CreateNetwork with Kind=nat, Parent='', MTU=1440; got %+v", be.created)
	}

	// 2. CNI NAT bridge conflist must NOT be overwritten as epair by lannet.Edit,
	//    and must report "locked" when attached.
	cniDir := t.TempDir()
	restoreCNI := hostnet.UseConflists(cniDir)
	defer restoreCNI()
	cniRaw := `{
  "cniVersion": "0.4.0",
  "name": "cninat",
  "plugins": [{
    "type": "bridge",
    "bridge": "cni-podman1",
    "isGateway": true,
    "ipMasq": true,
    "ipam": {"type": "host-local", "ranges": [[{"subnet": "10.99.44.0/24", "gateway": "10.99.44.1"}]]}
  }]
}`
	if err := os.WriteFile(filepath.Join(cniDir, "cninat.conflist"), []byte(cniRaw), 0o644); err != nil {
		t.Fatal(err)
	}
	be2 := &fakeNetBackend{}
	s2 := &server{
		manager:   stack.NewManager(t.TempDir()),
		live:      newLiveStatus(),
		defEngine: "podman",
		backends:  map[string]engine.Backend{"podman": be2},
	}
	decorated := s2.decorateNetworks(context.Background(), be2, []engine.Network{
		{Name: "cninat", Driver: "bridge", Bridge: "cni-podman1", UsedBy: []string{"demo"}},
	})
	if decorated[0].Editable != "locked" {
		t.Fatalf("expected locked for attached CNI NAT bridge, got %q", decorated[0].Editable)
	}
	req2 := httptest.NewRequest(http.MethodPut, "/api/networks/cninat", bytes.NewReader(b))
	rec2 := httptest.NewRecorder()
	s2.handleNetworkDelete(rec2, req2)
	if rec2.Code != http.StatusOK && rec2.Code != http.StatusNoContent {
		t.Fatalf("expected 200/204 for idle CNI NAT edit, got %d: %s", rec2.Code, rec2.Body.String())
	}
	if len(be2.removed) != 1 || len(be2.created) != 1 || be2.created[0].Kind != "nat" || be2.created[0].Parent != "" {
		t.Fatalf("expected CNI NAT edit to recreate via backend as Kind=nat, got removed=%v created=%+v", be2.removed, be2.created)
	}
}
