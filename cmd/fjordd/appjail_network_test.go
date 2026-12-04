package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/hostnet"
)

// zensical's director as fjord generates it today: appjail's NAT virtualnet,
// plus a per-service expose.
const natDirector = `options:
  - virtualnet: ':<random> default'
  - nat:
services:
  zensical:
    name: zensical_zensical
    options:
      - container: 'args:--pull'
      - expose: '8000:8000 proto:tcp'
    oci:
      user: root
volumes:
  ZENSICAL_CONFIG_PATH:
    device: /containers/zensical/config
`

func seedNetwork(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	conf := `{"cniVersion":"0.4.0","name":"vlan5","plugins":[{"type":"epair","master":"vlan5bridge",
	  "ipam":{"type":"host-local","ranges":[[{"subnet":"192.168.5.0/24","gateway":"192.168.5.1"}]]}}]}`
	if err := os.WriteFile(filepath.Join(dir, "vlan5.conflist"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	// A DHCP network alongside it: every jail asks the wire for its own lease,
	// which is what lets several services share one network.
	dhcp := `{"cniVersion":"0.4.0","name":"vlan6","plugins":[{"type":"epair","master":"vlan6bridge",
	  "ipam":{"type":"dhcp"}}],"x-fjord":{"subnet":"192.168.6.0/24","gateway":"192.168.6.1"}}`
	if err := os.WriteFile(filepath.Join(dir, "vlan6.conflist"), []byte(dhcp), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hostnet.UseConflists(dir))
}

// The generated options must match what was proven by hand on jupiter:
// bridge + ifconfig + defaultrouter, and NO expose -- appjail refuses
// "expose requires the following options: virtualnet" alongside a bridge.
func TestSetDirectorNetworks(t *testing.T) {
	seedNetwork(t)
	out, err := setDirectorNetworks(context.Background(), natDirector, "zensical", []composepkg.Attachment{{Network: "vlan5", IP: "192.168.5.222"}})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	for _, want := range []string{
		"bridge: 'epair:zensical bridge:vlan5bridge'",
		"ifconfig: 'sb_zensical:192.168.5.222/24'",
		"defaultrouter: '192.168.5.1'",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, gone := range []string{"virtualnet", "nat:", "expose"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q survived:\n%s", gone, out)
		}
	}
	// Everything else must be preserved.
	for _, keep := range []string{"zensical_zensical", "args:--pull", "ZENSICAL_CONFIG_PATH"} {
		if !strings.Contains(out, keep) {
			t.Errorf("lost %q from the director:\n%s", keep, out)
		}
	}
}

func TestSetDirectorNetworksRejects(t *testing.T) {
	seedNetwork(t)
	if _, err := setDirectorNetworks(context.Background(), natDirector, "zensical", []composepkg.Attachment{{Network: "nosuch", IP: "192.168.5.222"}}); err == nil {
		t.Error("accepted an undefined network")
	}
	// appjail has no address pool for a network it does not manage, so an
	// address is required rather than auto-assigned.
	if _, err := setDirectorNetworks(context.Background(), natDirector, "zensical", []composepkg.Attachment{{Network: "vlan5"}}); err == nil {
		t.Error("accepted an empty address")
	}
}

// The name is used as "sb_<iface>", so it must be deterministic, valid, and
// short enough that the prefix still fits IFNAMSIZ.
func TestEpairName(t *testing.T) {
	cases := map[string]string{
		"zensical":    "zensical",
		"My-Stack_01": "mystack01",
		"radarr":      "radarr",
		"123":         "j123",
		"!!!":         "fjord",
	}
	for in, want := range cases {
		if got := epairName(in, "", 0, 0); got != want {
			t.Errorf("epairName(%q) = %q, want %q", in, got, want)
		}
	}
	// Names that already fit within ifaceMax (12) must not be hashed.
	if got := epairName("paperless", "db", 0, 0); got != "paperlessdb0" {
		t.Errorf("epairName(paperless, db, 0, 0) = %q, want paperlessdb0", got)
	}
	if got := epairName("immich", "redis", 1, 0); got != "immichredis1" {
		t.Errorf("epairName(immich, redis, 1, 0) = %q, want immichredis1", got)
	}
	// Names that overflow ifaceMax (12) are hashed so sibling stacks with a
	// shared prefix do not collide on the host epair interface.
	if a, b := epairName("audiobookshelf", "", 0, 0), epairName("audiobookshelf-2", "", 0, 0); a == b {
		t.Errorf("single-service long stack epairs collided: %q", a)
	}
	if a, b := epairName("paperless-ngx", "redis", 1, 0), epairName("paperless-ngx-2", "redis", 1, 0); a == b {
		t.Errorf("multi-service long stack epairs collided: %q", a)
	}
	for _, in := range []string{"zensical", "My-Stack_01", "averyveryverylongstackid", "audiobookshelf", "audiobookshelf-2", "123", "!!!"} {
		got := epairName(in, "", 0, 0)
		if len("sb_"+got) > 15 {
			t.Errorf("sb_%s exceeds IFNAMSIZ", got)
		}
		if got != epairName(in, "", 0, 0) {
			t.Errorf("epairName(%q) is not deterministic", in)
		}
	}
}

// Two networks means two epairs, each with its own address, and exactly one
// default route -- more than one and the jail's routing table is a coin toss.
func TestSetDirectorNetworksTwo(t *testing.T) {
	seedNetwork(t)
	if _, err := setDirectorNetworks(context.Background(), natDirector, "zensical", []composepkg.Attachment{
		{Network: "vlan5", IP: "192.168.5.222", MAC: "02:1a:2b:3c:4d:5e"},
		{Network: "vlan5", IP: "192.168.5.223"},
	}); err == nil {
		t.Fatal("accepted the same network twice")
	}
	out, err := setDirectorNetworks(context.Background(), natDirector, "zensical", []composepkg.Attachment{
		{Network: "vlan5", IP: "192.168.5.222", MAC: "02:1a:2b:3c:4d:5e"},
		{Network: "vlan6", IP: "192.168.6.222"},
	})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	for _, want := range []string{
		"bridge: 'epair:zensical bridge:vlan5bridge'",
		"macaddr: 'sb_zensical:02:1a:2b:3c:4d:5e'",
		"bridge: 'epair:zensical1 bridge:vlan6bridge'",
		"ifconfig: 'sb_zensical1:192.168.6.222/24'",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Count(out, "defaultrouter:") != 1 {
		t.Errorf("expected exactly one default route:\n%s", out)
	}
}

// Each network gets its own wire, and the first keeps the bare name so
// existing stacks are unchanged.
func TestEpairNameIndexed(t *testing.T) {
	if got := epairName("zensical", "", 0, 0); got != "zensical" {
		t.Errorf("first epair should keep the bare name, got %q", got)
	}
	if got := epairName("zensical", "", 0, 1); got != "zensical1" {
		t.Errorf("second epair should be suffixed, got %q", got)
	}
	// "sb_" + name must still fit IFNAMSIZ.
	long := epairName("averylongstackname", "", 0, 2)
	if len(long) > ifaceMax || !strings.HasSuffix(long, "2") {
		t.Errorf("long name not trimmed around its suffix: %q", long)
	}
}

// A long stack id starting with a digit used to collapse to one name for
// every network: "j" was prepended after trimming, which pushed it back over
// the limit, and the re-trim ate the suffix that made them distinct.
func TestEpairNameNoCollisionOnLongNumericID(t *testing.T) {
	seen := map[string]int{}
	for i := 0; i < 3; i++ {
		seen[epairName("101sonarrxyz", "", 0, i)]++
	}
	if len(seen) != 3 {
		t.Fatalf("names collided: %v", seen)
	}
	for name := range seen {
		if len(name) > ifaceMax {
			t.Errorf("%q is longer than IFNAMSIZ allows (%d)", name, ifaceMax)
		}
		if name[0] >= '0' && name[0] <= '9' {
			t.Errorf("%q starts with a digit", name)
		}
	}
}

// A host-networked bundle carries alias and ip4_inherit in its director
// options. appjail refuses both next to a network -- `alias` is declared
// exclusive with bridge/vnet, and `virtualnet` errors on ip4_inherit by name --
// so leaving them in place turned attaching a network into an exclusivity
// error rather than a jail on that network.
func TestSetDirectorNetworksDropsHostOptions(t *testing.T) {
	seedNetwork(t)
	const hostDirector = `options:
  - alias:
  - ip4_inherit:
  - ip6_inherit:
services:
  web:
    name: immich_web
    options:
      - from: ghcr.io/daemonless/immich-server:latest
`
	out, err := setDirectorNetworks(context.Background(), hostDirector, "immich", []composepkg.Attachment{{Network: "vlan5", IP: "192.168.5.40"}})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	for _, gone := range []string{"alias:", "ip4_inherit", "ip6_inherit"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q survived the attach -- appjail will refuse it:\n%s", gone, out)
		}
	}
	if !strings.Contains(out, "bridge: 'epair:immich bridge:vlan5bridge'") {
		t.Errorf("the network was not attached:\n%s", out)
	}
	// The bundle's own content is still the bundle's.
	if !strings.Contains(out, "immich_web") {
		t.Errorf("lost the service:\n%s", out)
	}
}

// Every jail needs its own epair. A project-level `epair:<stack>` works only
// while the project has one jail: with four, the first takes sb_<stack> into
// its vnet and the rest fail to start with "interface sb_<stack> does not
// exist" -- which is exactly how immich broke when it was put on a bridge.
func TestSetDirectorNetworksPerService(t *testing.T) {
	seedNetwork(t)
	const multi = `options:
  - alias:
  - ip4_inherit:
services:
  server:
    name: immich_server
    options:
      - from: ghcr.io/daemonless/immich-server:latest
  database:
    name: immich_database
    options:
      - from: ghcr.io/daemonless/immich-postgres:latest
`
	out, err := setDirectorNetworks(context.Background(), multi, "immich", []composepkg.Attachment{{Network: "vlan6"}})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	// One epair per service, and no two the same.
	ifaces := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if _, rest, ok := strings.Cut(line, "epair:"); ok {
			name, _, _ := strings.Cut(rest, " ")
			if ifaces[name] {
				t.Errorf("two services share epair %q:\n%s", name, out)
			}
			ifaces[name] = true
		}
	}
	if len(ifaces) != 2 {
		t.Errorf("want one epair per service, got %d:\n%s", len(ifaces), out)
	}
	// Every name has to fit IFNAMSIZ once appjail prefixes the jail side.
	for name := range ifaces {
		if len("sb_"+name) > 15 {
			t.Errorf("sb_%s exceeds IFNAMSIZ", name)
		}
	}
	// Nothing networking-related left at project level: appjail applies a
	// project option to every jail, which overrides what the services declare.
	head, _, _ := strings.Cut(out, "services:")
	for _, gone := range []string{"alias", "ip4_inherit", "bridge:", "virtualnet"} {
		if strings.Contains(head, gone) {
			t.Errorf("%q survived at project level:\n%s", gone, head)
		}
	}
	// And the bundle's own per-service options are untouched.
	if strings.Count(out, "from: ghcr.io/daemonless/") != 2 {
		t.Errorf("lost a service's from::\n%s", out)
	}
}

// An address names one interface. With several services only the first can
// hold it, and the rest need allocation they can ask for -- which a static or
// range network has not got.
func TestSetDirectorNetworksPinNeedsOneService(t *testing.T) {
	seedNetwork(t)
	const multi = `services:
  a:
    name: s_a
    options: []
  b:
    name: s_b
    options: []
`
	_, err := setDirectorNetworks(context.Background(), multi, "s", []composepkg.Attachment{{Network: "vlan5", IP: "192.168.5.9"}})
	if err == nil {
		t.Fatal("accepted one address for two jails")
	}
	if !strings.Contains(err.Error(), "address of its own") {
		t.Errorf("error should say why: %v", err)
	}
}

// immich's immich-server and immich-machine-learning differ only past the
// twelfth character, which is where the name has to be cut to fit IFNAMSIZ.
// Both trimmed to "immichimmich": the first jail took sb_immichimmich into its
// vnet and the second failed to start with "interface sb_immichimmich does not
// exist" -- the per-project epair bug again, one level down.
func TestEpairNamePerServiceNoCollision(t *testing.T) {
	services := []string{"immich-server", "immich-machine-learning", "redis", "database"}
	seen := map[string]string{}
	for i, svc := range services {
		for n := 0; n < 2; n++ {
			name := epairName("immich", svc, i, n)
			if len(name) > ifaceMax {
				t.Errorf("%q is longer than IFNAMSIZ allows (%d)", name, ifaceMax)
			}
			key := svc + "/" + strconv.Itoa(n)
			if prev, dup := seen[name]; dup {
				t.Errorf("%s and %s both got %q", prev, key, name)
			}
			seen[name] = key
		}
	}
}

// A one-service stack keeps the name it already has on disk and in its jail:
// the service index is only added when there is something to tell apart.
func TestEpairNameSingleServiceUnchanged(t *testing.T) {
	if got := epairName("zensical", "", 0, 0); got != "zensical" {
		t.Errorf("single-service epair changed name to %q", got)
	}
}

// A dual-stack network seeds both families the way a conflist carries them:
// a second range, which is how host-local already understands IPv6.
func seedDualStackNetwork(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	conf := `{"cniVersion":"0.4.0","name":"vlan5","plugins":[{"type":"epair","master":"vlan5bridge",
	  "ipam":{"type":"host-local","ranges":[
	    [{"subnet":"192.168.5.0/24","gateway":"192.168.5.1"}],
	    [{"subnet":"fd00:4:105::/64","gateway":"fd00:4:105::1"}]]}}]}`
	if err := os.WriteFile(filepath.Join(dir, "vlan5.conflist"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hostnet.UseConflists(dir))
}

// The v6 half uses `ifconfig6` so AppJail writes `ifconfig_<iface>_ipv6` rather
// than appending `inet6` onto `ifconfig_<iface>`. appjail splits `ifconfig6=` on
// the first colon, so colons in the IPv6 address stay safely in options.
func TestSetDirectorNetworksDualStack(t *testing.T) {
	seedDualStackNetwork(t)
	out, err := setDirectorNetworks(context.Background(), natDirector, "zensical",
		[]composepkg.Attachment{{Network: "vlan5", IP: "192.168.5.222", IP6: "fd00:4:105::222"}})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	for _, want := range []string{
		"ifconfig: 'sb_zensical:192.168.5.222/24'",
		"ifconfig6: 'sb_zensical:inet6 fd00:4:105::222/64'",
		"defaultrouter: '192.168.5.1'",
		"defaultrouter6: 'fd00:4:105::1'",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ifconfig: 'sb_zensical:inet6") {
		t.Errorf("IPv6 option must use ifconfig6, not ifconfig:\n%s", out)
	}
	atts := directorAttachments(out)
	if len(atts) != 1 || atts[0].IP != "192.168.5.222" || atts[0].IP6 != "fd00:4:105::222" {
		t.Fatalf("directorAttachments round-trip = %+v", atts)
	}
	cleared, err := clearDirectorNetworks(out)
	if err != nil {
		t.Fatalf("clearDirectorNetworks: %v", err)
	}
	for _, gone := range []string{"ifconfig:", "ifconfig6:", "defaultrouter:", "defaultrouter6:"} {
		if strings.Contains(cleared, gone) {
			t.Errorf("%q survived clearDirectorNetworks:\n%s", gone, cleared)
		}
	}
	disabled, err := disableDirectorNetworks(out)
	if err != nil {
		t.Fatalf("disableDirectorNetworks: %v", err)
	}
	for _, gone := range []string{"ifconfig:", "ifconfig6:", "defaultrouter:", "defaultrouter6:"} {
		if strings.Contains(disabled, gone) {
			t.Errorf("%q survived disableDirectorNetworks:\n%s", gone, disabled)
		}
	}
}

func TestParseNetOptionsDualStackAndLegacyInet6(t *testing.T) {
	seedDualStackNetwork(t)
	const dualNew = `services:
  app:
    name: app_app
    options:
      - bridge: 'epair:app bridge:vlan5bridge'
      - ifconfig: 'sb_app:192.168.5.20/24'
      - ifconfig6: 'sb_app:inet6 fd00:4:105::20/64'
`
	atts := directorAttachments(dualNew)
	if len(atts) != 1 || atts[0].IP != "192.168.5.20" || atts[0].IP6 != "fd00:4:105::20" {
		t.Fatalf("new ifconfig6 parse = %+v", atts)
	}

	const dualLegacy = `services:
  app:
    name: app_app
    options:
      - bridge: 'epair:app bridge:vlan5bridge'
      - ifconfig: 'sb_app:192.168.5.21/24'
      - ifconfig: 'sb_app:inet6 fd00:4:105::21/64'
`
	legacyAtts := directorAttachments(dualLegacy)
	if len(legacyAtts) != 1 || legacyAtts[0].IP != "192.168.5.21" || legacyAtts[0].IP6 != "fd00:4:105::21" {
		t.Fatalf("legacy ifconfig inet6 parse = %+v", legacyAtts)
	}

	const edgeCases = `services:
  app:
    name: app_app
    options:
      - bridge: 'epair:app bridge:vlan5bridge'
      - ifconfig: 'sb_app:inet 192.168.5.22/24'
      - ifconfig: 'sb_app:fd00:4:105::22/64'
      - ifconfig6: 'sb_app:inet6 accept_rtadv'
`
	edgeAtts := directorAttachments(edgeCases)
	if len(edgeAtts) != 1 || edgeAtts[0].IP != "192.168.5.22" || edgeAtts[0].IP6 != "fd00:4:105::22" {
		t.Fatalf("edge ifconfig parse = %+v", edgeAtts)
	}

	const nonAddrOnly = `services:
  app:
    name: app_app
    options:
      - bridge: 'epair:app bridge:vlan5bridge'
      - ifconfig6: 'sb_app:inet6 accept_rtadv'
`
	nonAddrAtts := directorAttachments(nonAddrOnly)
	if len(nonAddrAtts) != 1 || nonAddrAtts[0].IP != "" || nonAddrAtts[0].IP6 != "" {
		t.Fatalf("non-address token must not populate IP/IP6, got %+v", nonAddrAtts)
	}
}

// Without an IPv6 subnet fjord has no prefix length, and appjail configures
// the interface itself -- guessing /64 would put the jail on the wrong mask.
func TestSetDirectorNetworksIPv6NeedsASegment(t *testing.T) {
	seedNetwork(t) // v4 only
	_, err := setDirectorNetworks(context.Background(), natDirector, "zensical",
		[]composepkg.Attachment{{Network: "vlan5", IP: "192.168.5.222", IP6: "fd00:4:105::222"}})
	if err == nil {
		t.Fatal("accepted an IPv6 address on a network with no IPv6 segment")
	}
	if !strings.Contains(err.Error(), "IPv6") {
		t.Errorf("error should name the problem, got: %v", err)
	}
}

func TestDisableDirectorNetworksClearsPerServiceAndKeepsDeviceRules(t *testing.T) {
	seedNetwork(t)
	const directorWithGPU = `options:
  - virtualnet: ':<random> default'
  - nat:
services:
  immich:
    name: immich_immich
    options:
      - container: 'args:--pull'
      - device: 'path dri unhide'
      - expose: '2283:2283 proto:tcp'
`
	attached, err := setDirectorNetworks(context.Background(), directorWithGPU, "immich", []composepkg.Attachment{{Network: "vlan6"}})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	if !strings.Contains(attached, "device: 'path dri unhide'") {
		t.Fatalf("attach stripped non-BPF device rule:\n%s", attached)
	}
	if !strings.Contains(attached, "device: 'path bpf unhide'") {
		t.Fatalf("attach did not add BPF device rule for DHCP:\n%s", attached)
	}
	disabled, err := disableDirectorNetworks(attached)
	if err != nil {
		t.Fatalf("disableDirectorNetworks: %v", err)
	}
	for _, gone := range []string{"bridge:", "dhcp:", "ifconfig:", "defaultrouter", "path bpf unhide", "virtualnet", "nat:", "expose"} {
		if strings.Contains(disabled, gone) {
			t.Errorf("%q survived disableDirectorNetworks:\n%s", gone, disabled)
		}
	}
	for _, keep := range []string{"device: 'path dri unhide'", "container: 'args:--pull'"} {
		if !strings.Contains(disabled, keep) {
			t.Errorf("lost %q after disableDirectorNetworks:\n%s", keep, disabled)
		}
	}
}

func TestDirectorAttachmentsDisambiguatesSharedBridge(t *testing.T) {
	dir := t.TempDir()
	// Lexical order puts t-lan-dhcp before t-lan-pool and t-lan-static, all sharing tlanbr.
	files := map[string]string{
		"t-lan-dhcp.conflist": `{"cniVersion":"0.4.0","name":"t-lan-dhcp","plugins":[{"type":"epair","master":"tlanbr","ipam":{"type":"dhcp"}}]}`,
		"t-lan-pool.conflist": `{"cniVersion":"0.4.0","name":"t-lan-pool","plugins":[{"type":"epair","master":"tlanbr","ipam":{"type":"host-local","ranges":[[{"subnet":"192.168.99.0/24","rangeStart":"192.168.99.100","rangeEnd":"192.168.99.150","gateway":"192.168.99.1"}]]}}]}`,
		"t-lan-static.conflist": `{
  "cniVersion":"0.4.0",
  "name":"t-lan-static",
  "x-fjord":{"subnet":"192.168.99.0/24","gateway":"192.168.99.1","subnet6":"fd86:c3::/64","gateway6":"fd86:c3::1"},
  "plugins":[{"type":"epair","master":"tlanbr","ipam":{"type":"static"}}]
}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(hostnet.UseConflists(dir))

	// Static attachment on t-lan-static must resolve to t-lan-static even when t-lan-dhcp sorts first.
	const staticDir = `services:
  web:
    name: t_aj_web
    options:
      - bridge: 'epair:taj bridge:tlanbr'
      - ifconfig: 'sb_taj:192.168.99.239/24'
      - defaultrouter: '192.168.99.1'
      - ifconfig6: 'sb_taj:inet6 fd86:c3::239/64'
      - defaultrouter6: 'fd86:c3::1'
`
	staticCompose := "services:\n  web:\n    image: app\n    networks:\n      t-lan-static:\n        ipv4_address: 192.168.99.239\nnetworks:\n  t-lan-static:\n    external: true\n"
	atts := directorAttachmentsWithCompose(staticDir, staticCompose)
	if len(atts) != 1 || atts[0].Network != "t-lan-static" || atts[0].IP != "192.168.99.239" || atts[0].IP6 != "fd86:c3::239" {
		t.Fatalf("static attachment = %+v, want t-lan-static", atts)
	}

	// Pool vs static on the same bridge/v4-subnet disambiguates via compose hint.
	const v4Dir = `services:
  web:
    name: t_aj_web
    options:
      - bridge: 'epair:taj bridge:tlanbr'
      - ifconfig: 'sb_taj:192.168.99.239/24'
      - defaultrouter: '192.168.99.1'
`
	poolCompose := "services:\n  web:\n    image: app\n    networks:\n      t-lan-pool:\n        ipv4_address: 192.168.99.239\nnetworks:\n  t-lan-pool:\n    external: true\n"
	poolAtts := directorAttachmentsWithCompose(v4Dir, poolCompose)
	if len(poolAtts) != 1 || poolAtts[0].Network != "t-lan-pool" {
		t.Fatalf("pool attachment = %+v, want t-lan-pool", poolAtts)
	}

	// DHCP attachment resolves to t-lan-dhcp even if compose hint is absent or stale.
	const dhcpDir = `services:
  web:
    name: t_aj_web
    options:
      - bridge: 'epair:taj bridge:tlanbr'
      - dhcp: 'sb_taj'
      - device: 'path bpf unhide'
`
	dhcpAtts := directorAttachmentsWithCompose(dhcpDir, staticCompose)
	if len(dhcpAtts) != 1 || dhcpAtts[0].Network != "t-lan-dhcp" {
		t.Fatalf("dhcp attachment = %+v, want t-lan-dhcp", dhcpAtts)
	}
}
