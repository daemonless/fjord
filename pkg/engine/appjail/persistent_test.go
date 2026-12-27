package appjail

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
)

func TestBuildJailTemplateBodyIncludesAllowAndHooks(t *testing.T) {
	got := buildJailTemplateBody(jailTemplateOpts{
		isOCI:     true,
		isLinux:   false,
		allow:     []string{"mlock", "allow.raw_sockets", "allow.sysvipc", "allow.mlock"},
		prestart:  "/var/db/fjord/appjail-net/pkg.sh prestart",
		poststart: "/var/db/fjord/appjail-net/pkg.sh poststart",
	})
	for _, want := range []string{
		"persist\n",
		"allow.mlock\n",
		"allow.raw_sockets\n",
		"allow.sysvipc\n",
		"mount.devfs\n",
		`exec.prestart: "/var/db/fjord/appjail-net/pkg.sh prestart"`,
		`exec.poststart: "/var/db/fjord/appjail-net/pkg.sh poststart"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("template missing %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "allow.mlock") != 1 {
		t.Fatalf("expected deduplicated allow.mlock:\n%s", got)
	}
	if mac := jailEpairMAC("lanbridge", "pkg"); !strings.HasPrefix(mac, "58:9c:fc:") || len(mac) != 17 {
		t.Fatalf("unexpected MAC %q", mac)
	}
}

func TestParsePackageLines(t *testing.T) {
	raw := "tmux 3.5a\ngit 2.47.1\n\nemptyonly\n"
	got := parsePackageLines(raw)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	// Sorted alphabetically by Name.
	if got[0].Name != "emptyonly" || got[0].Version != "" {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Name != "git" || got[1].Version != "2.47.1" {
		t.Fatalf("got[1] = %+v", got[1])
	}
	if got[2].Name != "tmux" || got[2].Version != "3.5a" {
		t.Fatalf("got[2] = %+v", got[2])
	}
}

func TestParseServiceLines(t *testing.T) {
	raw := `
rcd sshd running YES
rcd cron stopped NO
rcctl mosquitto running
rcctl sshd stopped
`
	got := parseServiceLines(raw)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	// Sorted: cron, mosquitto, sshd (rcd takes precedence over rcctl for sshd).
	if got[0].Name != "cron" || got[0].Running || got[0].Enabled {
		t.Fatalf("cron = %+v", got[0])
	}
	if got[1].Name != "mosquitto" || !got[1].Running || !got[1].Enabled {
		t.Fatalf("mosquitto = %+v", got[1])
	}
	if got[2].Name != "sshd" || !got[2].Running || !got[2].Enabled {
		t.Fatalf("sshd = %+v", got[2])
	}
}

func TestFirstJailIPv4AndShortIface(t *testing.T) {
	ifconfig := `
lo0: flags=8049<UP,LOOPBACK,RUNNING,MULTICAST>
	inet 127.0.0.1 netmask 0xff000000
epair0b: flags=8843<UP,BROADCAST,RUNNING,SIMPLEX,MULTICAST>
	inet 192.168.86.142 netmask 0xffffff00 broadcast 192.168.86.255
`
	if got := firstJailIPv4(ifconfig); got != "192.168.86.142" {
		t.Fatalf("firstJailIPv4 = %q, want 192.168.86.142", got)
	}
	if got := shortIface("My-Very-Long_Jail-Name!"); got != "myverylong" {
		t.Fatalf("shortIface = %q, want myverylong", got)
	}
	if got := shortIface("123456789012"); got != "j123456789" {
		t.Fatalf("shortIface(digit) = %q, want j123456789", got)
	}
	if a, b := shortIndexedIface("myverylongjail", 0), shortIndexedIface("myverylongjail", 1); a == b || a != "myverylong" || b != "myverylon1" {
		t.Fatalf("shortIndexedIface collision: idx0=%q idx1=%q", a, b)
	}
}

func TestMergeFreeBSDReleasesAndNativeCheck(t *testing.T) {
	if !isNativeFreeBSDRelease("15.2-RELEASE") || !isNativeFreeBSDRelease("14.3-RELEASE-p2") {
		t.Fatal("expected FreeBSD release names to be native")
	}
	if isNativeFreeBSDRelease("alpine") || isNativeFreeBSDRelease("ghcr.io/freebsd/freebsd-runtime:15.2") {
		t.Fatal("expected OCI names/refs not to match native FreeBSD release")
	}
	local := []engine.JailRelease{{Arch: "amd64", Version: "15.1-RELEASE", Name: "default", Fetched: true}}
	remote := []string{"14.4-RELEASE", "15.1-RELEASE", "15.2-RELEASE", "15.3-RELEASE"}
	merged := mergeFreeBSDReleases("amd64", "15.2-RELEASE", 15, 2, local, remote)
	if len(merged) != 3 {
		t.Fatalf("len(merged) = %d, want 3: %+v", len(merged), merged)
	}
	if merged[0].Version != "15.2-RELEASE" || merged[0].Fetched {
		t.Fatalf("merged[0] = %+v, want unfetched 15.2-RELEASE", merged[0])
	}
	if merged[1].Version != "15.1-RELEASE" || !merged[1].Fetched {
		t.Fatalf("merged[1] = %+v, want fetched 15.1-RELEASE", merged[1])
	}
	if merged[2].Version != "14.4-RELEASE" || merged[2].Fetched {
		t.Fatalf("merged[2] = %+v, want unfetched 14.4-RELEASE", merged[2])
	}
}

func TestEpairDHCPHelperDoesNotSourceLeaseAndStripTemplateNetworking(t *testing.T) {
	script := buildEpairDHCPHelperScript("devbox", "bridge0", "sb_devbox", "58:9c:fc:01:02:03", "/var/db/fjord/appjail-net/devbox.lease", true)
	if strings.Contains(script, `. "$LEASE"`) {
		t.Fatalf("DHCP helper must not source $LEASE:\n%s", script)
	}
	if !strings.Contains(script, "while IFS='=' read -r k v") || !strings.Contains(script, "change default") {
		t.Fatalf("DHCP helper missing safe parser or route change:\n%s", script)
	}
	if !strings.Contains(script, `SET_GW="1"`) || !strings.Contains(script, "netmask 255.255.255.255 up") {
		t.Fatalf("primary DHCP helper missing SET_GW=1 or /32 same-subnet fallback:\n%s", script)
	}
	secScript := buildEpairDHCPHelperScript("devbox", "bridge0", "sb_devbox1", "58:9c:fc:01:02:04", "/var/db/fjord/appjail-net/devbox-devbox1.lease", false)
	if !strings.Contains(secScript, `SET_GW="0"`) {
		t.Fatalf("secondary DHCP helper must set SET_GW=0:\n%s", secScript)
	}

	staticHook, err := buildStaticEpairPoststart("devbox", "devbox1", "58:9c:fc:01:02:04", "192.168.86.244/24", "")
	if err != nil {
		t.Fatalf("buildStaticEpairPoststart: %v", err)
	}
	if !strings.Contains(staticHook, "192.168.86.244/32 up") || strings.Contains(staticHook, "default") {
		t.Fatalf("unexpected secondary static poststart hook: %s", staticHook)
	}

	// Verify Linux virtualnet + prestart hook uses AppJail '+:' append syntax, never '+='.
	linuxBody := buildJailTemplateBody(jailTemplateOpts{
		isOCI:      true,
		isLinux:    true,
		vnetBridge: "ajnet",
		prestart:   "/var/db/fjord/appjail-net/devbox.sh prestart",
	})
	if strings.Contains(linuxBody, "+=") || !strings.Contains(linuxBody, `exec.prestart+: "/var/db/fjord/appjail-net/devbox.sh prestart"`) {
		t.Fatalf("expected '+:' in AppJail template body, got:\n%s", linuxBody)
	}

	tpl := `persist
allow.mlock
mount.devfs
vnet
vnet.interface: "sb_devbox"
vnet.interface+: "sb_devbox1"
ip4.addr: ajnet|10.0.0.2/24
ip4.addr+: ajnet2|10.0.1.2/24
exec.prestart: "appjail network attach -b lanbridge epair:devbox"
exec.prestart+: "/var/db/fjord/appjail-net/devbox.sh prestart"
exec.poststart: "/var/db/fjord/appjail-net/devbox.sh poststart"
exec.poststop: "appjail network detach -b lanbridge -id epair:devbox"
exec.poststop+= "appjail network detach -b lanbridge -id epair:devbox1"
exec.start: "/bin/sh /etc/rc"
`
	kept := strings.Join(stripAppJailTemplateNetworking(tpl), "\n")
	for _, want := range []string{"persist", "allow.mlock", "mount.devfs", `exec.start: "/bin/sh /etc/rc"`} {
		if !strings.Contains(kept, want) {
			t.Fatalf("kept missing %q:\n%s", want, kept)
		}
	}
	for _, gone := range []string{"vnet", "ip4.addr", "appjail network", "appjail-net/"} {
		if strings.Contains(kept, gone) {
			t.Fatalf("kept still contains %q:\n%s", gone, kept)
		}
	}
}

func TestMultiInterfaceEpairHelpersAndIfconfigMapping(t *testing.T) {
	root := t.TempDir()
	t.Setenv("FJORD_STACKS_DIR", filepath.Join(root, "stacks"))

	p0, err := writeEpairDHCPHelper("devbox", "lanbridge", "devbox", "58:9c:fc:11:22:33", bridgeLease{IP: "192.168.86.243", Mask: "255.255.255.0", Gateway: "192.168.86.1"}, true)
	if err != nil {
		t.Fatalf("writeEpairDHCPHelper idx0: %v", err)
	}
	p1, err := writeEpairDHCPHelper("devbox", "lanbridge", "devbox1", "58:9c:fc:44:55:66", bridgeLease{IP: "192.168.86.244", Mask: "255.255.255.0", Gateway: "192.168.86.1"}, false)
	if err != nil {
		t.Fatalf("writeEpairDHCPHelper idx1: %v", err)
	}
	if p0 == p1 || filepath.Base(p0) != "devbox.sh" || filepath.Base(p1) != "devbox-devbox1.sh" {
		t.Fatalf("unexpected helper paths: p0=%q p1=%q", p0, p1)
	}
	removeEpairDHCPHelper("devbox")
	for _, p := range []string{
		p0,
		strings.TrimSuffix(p0, ".sh") + ".lease",
		p1,
		strings.TrimSuffix(p1, ".sh") + ".lease",
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed, stat err = %v", p, err)
		}
	}

	named := persistentAttachmentIfacesWith("devbox", true, []compose.Attachment{
		{Network: "lan86"},
		{Network: "lan2"},
		{Network: "ajnet"},
	}, func(n string) bool { return n == "lan86" || n == "lan2" })
	if named[0].Iface != "sb_devbox" || named[1].Iface != "sb_devbox1" || named[2].Iface != "eb_devbox2" {
		t.Fatalf("unexpected persistent VNET ifaces: %+v", named)
	}

	nonVnetLinux := persistentAttachmentIfacesWith("devbox", true, []compose.Attachment{
		{Network: "ajnet"},
	}, func(string) bool { return false })
	if nonVnetLinux[0].Iface != "ajnet" {
		t.Fatalf("unexpected non-VNET Linux iface: %+v", nonVnetLinux)
	}

	ifconfig := `lo0: flags=1008049<UP,LOOPBACK,RUNNING,MULTICAST,LOWER_UP> metric 0 mtu 16384
	inet 127.0.0.1 netmask 0xff000000
sb_devbox: flags=1008843<UP,BROADCAST,RUNNING,SIMPLEX,MULTICAST,LOWER_UP> metric 0 mtu 1500
	ether 58:9c:fc:11:22:33
	inet 192.168.86.243 netmask 0xffffff00 broadcast 192.168.86.255
sb_devbox1: flags=1008843<UP,BROADCAST,RUNNING,SIMPLEX,MULTICAST,LOWER_UP> metric 0 mtu 1500
	ether 58:9c:fc:44:55:66
	inet 192.168.86.244 netmask 0xffffffff broadcast 192.168.86.244
`
	first, byIface, all := parseIfconfigIPv4ByIface(ifconfig)
	if first != "192.168.86.243" || len(all) != 2 || byIface["sb_devbox"] != "192.168.86.243" || byIface["sb_devbox1"] != "192.168.86.244" {
		t.Fatalf("parseIfconfigIPv4ByIface = (%q, %+v, %+v)", first, byIface, all)
	}

	if !needsAppJailTemplateRepair("persist\nexec.poststop+= \"cmd\"\n") {
		t.Fatal("expected '+=' template to require repair")
	}
	if !needsAppJailTemplateRepair("persist\nvnet\nvnet.interface: \"sb_a\"\nvnet.interface: \"sb_a1\"\n") {
		t.Fatal("expected duplicate 'vnet.interface:' without '+:' to require repair")
	}
	if needsAppJailTemplateRepair("persist\nvnet\nvnet.interface: \"sb_a\"\nvnet.interface+: \"sb_a1\"\nexec.poststop+: \"cmd\"\n") {
		t.Fatal("valid '+:' template should not require repair")
	}
}

func TestEnsureSafeJailMountTargetsAndAllowFlags(t *testing.T) {
	jailRoot := t.TempDir()

	// Clean nested mount target is created strictly inside jailRoot.
	if err := ensureSafeJailMountTargets(jailRoot, []string{"/mnt/data/sub"}); err != nil {
		t.Fatalf("clean mount target failed: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(jailRoot, "mnt", "data", "sub")); err != nil || !fi.IsDir() {
		t.Fatalf("expected created dir inside jailRoot, err=%v", err)
	}

	// Guest-planted symlink escaping jailRoot is rejected.
	if err := os.Symlink("../../../etc", filepath.Join(jailRoot, "media")); err != nil {
		t.Fatal(err)
	}
	if err := ensureSafeJailMountTargets(jailRoot, []string{"/media/sub"}); !errors.Is(err, engine.ErrInvalidInput) {
		t.Fatalf("symlink escape target: err = %v, want ErrInvalidInput", err)
	}

	// Non-directory existing mount target is rejected.
	if err := os.WriteFile(filepath.Join(jailRoot, "regular"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureSafeJailMountTargets(jailRoot, []string{"/regular"}); !errors.Is(err, engine.ErrInvalidInput) {
		t.Fatalf("file target: err = %v, want ErrInvalidInput", err)
	}
}
