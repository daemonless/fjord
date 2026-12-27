package appjail

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/stack"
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
	// Sorted: cron, mosquitto, sshd (rcctl takes precedence over rcd for sshd).
	if got[0].Name != "cron" || got[0].Running || got[0].Enabled {
		t.Fatalf("cron = %+v", got[0])
	}
	if got[1].Name != "mosquitto" || !got[1].Running || !got[1].Enabled {
		t.Fatalf("mosquitto = %+v", got[1])
	}
	if got[2].Name != "sshd" || got[2].Running || !got[2].Enabled {
		t.Fatalf("sshd = %+v, want rcctl precedence (Running=false, Enabled=true)", got[2])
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
exec.prestart+: "appjail nat on jail \"${name}\""
exec.prestart+: "appjail expose on \"${name}\""
exec.poststart: "/var/db/fjord/appjail-net/devbox.sh poststart"
exec.poststop: "appjail network detach -b lanbridge -id epair:devbox"
exec.poststop+= "appjail network detach -b lanbridge -id epair:devbox1"
exec.poststop+: "appjail nat off jail \"${name}\""
exec.poststop+: "appjail expose off \"${name}\""
exec.start: "/bin/sh /etc/rc"
`
	kept := strings.Join(stripAppJailTemplateNetworking(tpl), "\n")
	for _, want := range []string{"persist", "allow.mlock", "mount.devfs", `exec.start: "/bin/sh /etc/rc"`} {
		if !strings.Contains(kept, want) {
			t.Fatalf("kept missing %q:\n%s", want, kept)
		}
	}
	for _, gone := range []string{"vnet", "ip4.addr", "appjail network", "appjail nat", "appjail expose", "appjail-net/"} {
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

func TestApplyJailConfigStagesBeforeStopAndRollsBack(t *testing.T) {
	root := t.TempDir()
	t.Setenv("FJORD_STACKS_DIR", filepath.Join(root, "stacks"))

	jailBase := filepath.Join(root, "jails", "devbox")
	jailRoot := filepath.Join(jailBase, "jail")
	confDir := filepath.Join(jailBase, "conf")
	if err := os.MkdirAll(jailRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	origTpl := "persist\nallow.mlock\nmount.devfs\nvnet\nexec.prestart: \"/old/helper prestart\"\n"
	tplPath := filepath.Join(confDir, "template.conf")
	if err := os.WriteFile(tplPath, []byte(origTpl), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-existing DHCP helper + lease that must survive a failed DHCP stage or post-stop rollback.
	helperDir := appjailNetHelperDir()
	if err := os.MkdirAll(helperDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldSh := filepath.Join(helperDir, "devbox.sh")
	oldLease := filepath.Join(helperDir, "devbox.lease")
	if err := os.WriteFile(oldSh, []byte("#!/bin/sh\n# old helper\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldLease, []byte("IP=192.168.86.10\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeBin := filepath.Join(root, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(root, "appjail.log")
	appjailScript := `#!/bin/sh
echo "AJ:$*" >> ` + logFile + `
case "$*" in
  "jail get -I -- devbox path")
    echo "` + jailRoot + `"
    exit 0
    ;;
  "status -q devbox")
    exit 0
    ;;
  "fstab jail devbox list -HIpt device mountpoint type options")
    echo "/mnt/old /old nullfs rw"
    exit 0
    ;;
  "fstab jail devbox list -HIpt nro type")
    echo "0 nullfs"
    exit 0
    ;;
  "fstab jail devbox compile")
    if [ "${FAIL_COMPILE:-0}" = "1" ]; then
      echo "compile boom" >&2
      exit 1
    fi
    exit 0
    ;;
  "network reserve -j devbox -n ajnet -a forceauto")
    echo "10.0.0.12"
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(fakeBin, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+":/bin:/usr/bin")

	origEpairFn := epairNetForFn
	origLeaseFn := acquireBridgeLeaseFn
	t.Cleanup(func() {
		epairNetForFn = origEpairFn
		acquireBridgeLeaseFn = origLeaseFn
	})
	epairNetForFn = func(netName string) (hostnet.Network, bool) {
		if netName == "lan86" {
			return hostnet.Network{Name: "lan86", Type: "epair", Bridge: "bridge0"}, true
		}
		return hostnet.Network{}, false
	}

	// 1. DHCP lease failure aborts BEFORE stopping the jail or deleting old helpers/template.
	acquireBridgeLeaseFn = func(context.Context, string, string, string, io.Writer) (bridgeLease, error) {
		return bridgeLease{}, errors.New("no DHCP server answered")
	}
	stDHCP := &stack.Stack{
		Name: "devbox",
		Compose: `services:
  devbox:
    image: 15.2-RELEASE
    networks:
      - lan86
networks:
  lan86:
    external: true
`,
		State: &stack.State{PersistentJail: true},
	}
	var out bytes.Buffer
	b := NewBackend()
	if err := b.ApplyJailConfig(context.Background(), stDHCP, &out); err == nil || !strings.Contains(err.Error(), "no DHCP server") {
		t.Fatalf("expected DHCP failure, got %v", err)
	}
	logRaw, _ := os.ReadFile(logFile)
	if strings.Contains(string(logRaw), "AJ:stop devbox") {
		t.Fatalf("jail must NOT be stopped when DHCP staging fails:\n%s", string(logRaw))
	}
	if gotSh, err := os.ReadFile(oldSh); err != nil || !strings.Contains(string(gotSh), "old helper") {
		t.Fatalf("old helper was altered or deleted on DHCP failure: err=%v body=%q", err, string(gotSh))
	}
	if gotTpl, err := os.ReadFile(tplPath); err != nil || string(gotTpl) != origTpl {
		t.Fatalf("template.conf was altered on DHCP failure: err=%v body=%q", err, string(gotTpl))
	}

	// 2. Post-stop failure (fstab compile) restores template.conf, fstab, helpers, and restarts the running jail.
	_ = os.WriteFile(logFile, nil, 0o644)
	t.Setenv("FAIL_COMPILE", "1")
	stVnet := &stack.Stack{
		Name: "devbox",
		Compose: `services:
  devbox:
    image: 15.2-RELEASE
    networks:
      - ajnet
networks:
  ajnet:
    external: true
`,
		State: &stack.State{PersistentJail: true},
	}
	out.Reset()
	if err := b.ApplyJailConfig(context.Background(), stVnet, &out); err == nil || !strings.Contains(err.Error(), "compile fstab") {
		t.Fatalf("expected compile fstab failure, got %v", err)
	}
	log2, _ := os.ReadFile(logFile)
	s2 := string(log2)
	if !strings.Contains(s2, "AJ:stop devbox") || !strings.Contains(s2, "AJ:start devbox") {
		t.Fatalf("expected running jail to be restarted on post-stop rollback:\n%s", s2)
	}
	if !strings.Contains(s2, "AJ:fstab jail devbox set -d /mnt/old -m /old -t nullfs -o rw") {
		t.Fatalf("expected previous fstab entry to be restored on rollback:\n%s", s2)
	}
	if gotSh, err := os.ReadFile(oldSh); err != nil || !strings.Contains(string(gotSh), "old helper") {
		t.Fatalf("old helper not restored on rollback: err=%v body=%q", err, string(gotSh))
	}
	if gotLease, err := os.ReadFile(oldLease); err != nil || string(gotLease) != "IP=192.168.86.10\n" {
		t.Fatalf("old lease not restored on rollback: err=%v body=%q", err, string(gotLease))
	}
	if gotTpl, err := os.ReadFile(tplPath); err != nil || string(gotTpl) != origTpl {
		t.Fatalf("template.conf not restored on rollback: err=%v body=%q", err, string(gotTpl))
	}
}

func TestApplyJailConfigPortsNatAllowAndPersistentStatusPorts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("FJORD_STACKS_DIR", filepath.Join(root, "stacks"))

	jailBase := filepath.Join(root, "jails", "webjail")
	jailRoot := filepath.Join(jailBase, "jail")
	confDir := filepath.Join(jailBase, "conf")
	if err := os.MkdirAll(jailRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Starts on epair with stale allow.sysvipc.
	origTpl := "persist\nallow.sysvipc\nmount.devfs\nvnet\nvnet.interface: \"sb_webjail\"\nexec.prestart: \"appjail network attach -b bridge0 epair:webjail\"\n"
	tplPath := filepath.Join(confDir, "template.conf")
	if err := os.WriteFile(tplPath, []byte(origTpl), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeBin := filepath.Join(root, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(root, "appjail.log")
	appjailScript := `#!/bin/sh
echo "AJ:$*" >> ` + logFile + `
case "$*" in
  "jail get -I -- webjail path")
    echo "` + jailRoot + `"
    exit 0
    ;;
  "jail get -I -- webjail network_ip4")
    echo "10.0.0.22"
    exit 0
    ;;
  "status -q webjail")
    exit 0
    ;;
  "network reserve -j webjail -n ajnet -a forceauto")
    echo "10.0.0.22"
    exit 0
    ;;
  "nat list jail -HIpt webjail network")
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(fakeBin, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+":/bin:/usr/bin")

	origEpairFn := epairNetForFn
	t.Cleanup(func() { epairNetForFn = origEpairFn })
	epairNetForFn = func(string) (hostnet.Network, bool) { return hostnet.Network{}, false }

	st := &stack.Stack{
		Name: "webjail",
		Compose: `services:
  webjail:
    image: 15.2-RELEASE
    annotations:
      org.freebsd.jail.allow.mlock: "true"
      org.freebsd.jail.allow.raw_sockets: "true"
    ports:
      - "8080:80/tcp"
      - "5353:5353/udp"
    networks:
      - ajnet
networks:
  ajnet:
    external: true
`,
		State: &stack.State{PersistentJail: true},
	}

	var out bytes.Buffer
	b := NewBackend()
	if err := b.ApplyJailConfig(context.Background(), st, &out); err != nil {
		t.Fatalf("ApplyJailConfig failed: %v\n%s", err, out.String())
	}

	tplBytes, err := os.ReadFile(tplPath)
	if err != nil {
		t.Fatal(err)
	}
	tplText := string(tplBytes)
	for _, want := range []string{
		"allow.mlock\n",
		"allow.raw_sockets\n",
		`appjail nat on jail \"${name}\"`,
		`appjail nat off jail \"${name}\"`,
		`appjail expose on \"${name}\"`,
		`appjail expose off \"${name}\"`,
	} {
		if !strings.Contains(tplText, want) {
			t.Fatalf("updated template.conf missing %q:\n%s", want, tplText)
		}
	}
	if strings.Contains(tplText, "allow.sysvipc") {
		t.Fatalf("updated template.conf still contains removed allow.sysvipc:\n%s", tplText)
	}

	callsRaw, _ := os.ReadFile(logFile)
	calls := string(callsRaw)
	for _, wantCall := range []string{
		"AJ:nat add jail -n ajnet -- webjail",
		"AJ:expose remove all webjail",
		"AJ:expose set -k ajnet -p 8080:80 -t -- webjail",
		"AJ:expose set -k ajnet -p 5353:5353 -u -- webjail",
	} {
		if !strings.Contains(calls, wantCall) {
			t.Fatalf("missing expected appjail call %q:\n%s", wantCall, calls)
		}
	}

	status := persistentStatus(context.Background(), st)
	if len(status.Containers) != 1 || len(status.Containers[0].Ports) != 2 {
		t.Fatalf("expected 2 ports in persistentStatus, got: %+v", status)
	}
	p0, p1 := status.Containers[0].Ports[0], status.Containers[0].Ports[1]
	if p0.HostPort != 8080 || p0.ContainerPort != 80 || p1.HostPort != 5353 || p1.Protocol != "udp" {
		t.Fatalf("unexpected persistentStatus ports: %+v", status.Containers[0].Ports)
	}
}

func TestReleasesReturnsImmediatelyWhenRemoteStalls(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<a href="14.2-RELEASE/">14.2-RELEASE/</a>`))
	}))

	fakeBin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	appjailScript := "#!/bin/sh\necho 'ARCH VERSION NAME'\necho 'amd64 15.1-RELEASE default'\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "appjail"), []byte(appjailScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+":/bin:/usr/bin")

	remoteReleasesMu.Lock()
	origURL := remoteReleasesBaseURL
	origClient := remoteReleasesClient
	origCached := remoteReleasesCached
	origFetched := remoteReleasesFetched
	origErrAt := remoteReleasesErrAt
	remoteReleasesBaseURL = srv.URL
	remoteReleasesClient = srv.Client()
	remoteReleasesCached = nil
	remoteReleasesFetched = time.Time{}
	remoteReleasesErrAt = time.Time{}
	remoteReleasesMu.Unlock()
	invalidateReleasesCache()

	t.Cleanup(func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
		remoteReleasesMu.Lock()
		done := remoteReleasesDone
		remoteReleasesMu.Unlock()
		if done != nil {
			<-done
		}
		srv.Close()
		remoteReleasesMu.Lock()
		remoteReleasesBaseURL = origURL
		remoteReleasesClient = origClient
		remoteReleasesCached = origCached
		remoteReleasesFetched = origFetched
		remoteReleasesErrAt = origErrAt
		remoteReleasesMu.Unlock()
		invalidateReleasesCache()
	})

	b := NewBackend()
	start := time.Now()
	rels, err := b.Releases(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Releases failed: %v", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("Releases blocked for %v while remote stalled, want <500ms", elapsed)
	}
	foundLocal := false
	for _, r := range rels {
		if r.Version == "15.1-RELEASE" && r.Fetched {
			foundLocal = true
		}
	}
	if !foundLocal {
		t.Fatalf("expected local fetched 15.1-RELEASE immediately, got: %+v", rels)
	}

	// Unblock remote server and wait for singleflight background refresh.
	close(unblock)
	remoteReleasesMu.Lock()
	done := remoteReleasesDone
	remoteReleasesMu.Unlock()
	if done == nil {
		t.Fatal("expected singleflight background refresh to start")
	}
	<-done

	relsAfter, err := b.Releases(context.Background())
	if err != nil {
		t.Fatalf("Releases after refresh failed: %v", err)
	}
	foundRemote := false
	for _, r := range relsAfter {
		if r.Version == "14.2-RELEASE" && !r.Fetched {
			foundRemote = true
		}
	}
	if !foundRemote {
		t.Fatalf("expected refreshed remote 14.2-RELEASE, got: %+v", relsAfter)
	}
}
