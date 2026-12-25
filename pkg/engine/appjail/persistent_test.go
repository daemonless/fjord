package appjail

import (
	"strings"
	"testing"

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
	script := buildEpairDHCPHelperScript("devbox", "bridge0", "sb_devbox", "58:9c:fc:01:02:03", "/var/db/fjord/appjail-net/devbox.lease")
	if strings.Contains(script, `. "$LEASE"`) {
		t.Fatalf("DHCP helper must not source $LEASE:\n%s", script)
	}
	if !strings.Contains(script, "while IFS='=' read -r k v") || !strings.Contains(script, "change default") {
		t.Fatalf("DHCP helper missing safe parser or route change:\n%s", script)
	}

	tpl := `persist
allow.mlock
mount.devfs
vnet
vnet.interface: "eb_devbox"
exec.prestart: "appjail network plug -e devbox -n ajnet"
exec.poststart: "appjail network assign -d -e devbox -j devbox -n ajnet"
exec.poststop: "appjail network unplug ajnet devbox"
exec.start: "/bin/sh /etc/rc"
`
	kept := strings.Join(stripAppJailTemplateNetworking(tpl), "\n")
	for _, want := range []string{"persist", "allow.mlock", "mount.devfs", `exec.start: "/bin/sh /etc/rc"`} {
		if !strings.Contains(kept, want) {
			t.Fatalf("kept missing %q:\n%s", want, kept)
		}
	}
	for _, gone := range []string{"vnet", "appjail network"} {
		if strings.Contains(kept, gone) {
			t.Fatalf("kept still contains %q:\n%s", gone, kept)
		}
	}
}
