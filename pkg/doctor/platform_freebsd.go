//go:build freebsd

package doctor

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/engine/appjail"
	"github.com/daemonless/fjord/pkg/engine/podman"
)

// hostMode is "container" when fjordd runs in a jail (an OCI-deployed
// fjordd is one), else "host". On its own: building the checks reads the
// interfaces and runs appjail to write their fixes.
func hostMode() string {
	if engine.Jailed() {
		return "container"
	}
	return "host"
}

// platform describes FreeBSD: mode via the jail sysctl (an OCI-deployed fjordd
// is a jail), installs via pkg(8). A Python package is named by its port
// origin (sysutils/podman-compose): its package name carries the Python
// flavor (py312-) and changes on every flavor bump.
func platform(cfg Config) platformInfo {
	mode := hostMode()
	_, pkgErr := exec.LookPath("pkg")
	zone := hostZone("/usr/share/zoneinfo", cfg.TimeZone)
	backend, dnsPath := podmanNetBackend()
	checks := []Check{
		{
			ID: "podman", Name: "podman CLI", Engine: "podman",
			Probe: binProbe("podman"),
			Why:   "Runs the containers. Every stack on the podman engine is created, started and inspected through it.",
			Fix:   "pkg install -y podman",
			Pkg:   map[string]string{"freebsd": "podman"},
		},
		// Before the socket: podman's service cannot start on storage it
		// cannot use, so Setup fixes this first.
		storageDriverCheck(),
		{
			ID: "socket", Name: "podman API socket", Engine: "podman",
			Probe: socketProbe,
			Install: func(ctx context.Context, w io.Writer) error {
				// On a fresh UFS install, `pkg install podman` creates
				// storage.conf with driver = "zfs" after the initial probe.
				// Switch to vfs before starting podman_service so Setup
				// succeeds in one pass.
				if st, _ := storageDriverStatus(podmanStorageConf, fsTypeOf); st == Fail {
					root := "/var/db/containers/storage"
					if b, err := os.ReadFile(podmanStorageConf); err == nil {
						if r := parseGraphRoot(string(b)); r != "" {
							root = r
						}
					}
					if err := useVFS(podmanStorageConf, w); err != nil {
						return err
					}
					if err := moveFailedStore(root, fsTypeOf, w); err != nil {
						return err
					}
				}
				return enableService("podman_service", "podman_service_enable")(ctx, w)
			},
			Commands: serviceCommands("podman_service", "podman_service_enable"),
			Action:   "Start podman's API service",
			Why:      "fjord talks to podman over its API socket for status, logs and shells. Without it the podman engine is blind, even with podman installed.",
			Fix:      "sysrc podman_service_enable=YES\nservice podman_service onerestart",
		},
		{
			ID: "podman-stale", Name: "podman API service is current", Engine: "podman", HostOnly: true,
			Probe:    podmanServiceStaleProbe,
			Action:   "Restart podman's API service",
			Install:  restartService("podman_service"),
			Commands: []string{"service podman_service restart"},
			Why:      "`pkg upgrade` replaces podman and its runtime under a service that keeps running, and the old process cannot spawn an exec with binaries that moved. Everything keeps working except the shell, which fails with \"no such file or directory\" -- on a host where the CLI works perfectly, so it reads as a fjord bug. Nothing else notices, because starting and stopping stacks is unaffected. The service also reads podman's configuration only when it starts, so after a change of network backend it keeps showing the old one's networks while stacks start on the new one's.",
			Fix:      "service podman_service restart",
		},
		{
			ID: "compose", Name: "podman-compose", Engine: "podman",
			Probe: binProbe("podman-compose"),
			Why:   "Turns a stack's compose.yaml into containers. fjord hands it the file on every up, down and update.",
			Fix:   "pkg install -y sysutils/podman-compose",
			Pkg:   map[string]string{"freebsd": "sysutils/podman-compose"},
		},
		{
			ID: "conmon", Name: "conmon", Engine: "podman", HostOnly: true,
			Probe: binProbe("conmon"),
			Why:   "The per-container monitor podman starts everything through. It holds a container's I/O and exit status while podman itself isn't running.",
			Fix:   "pkg install -y conmon",
			Pkg:   map[string]string{"freebsd": "conmon"},
		},
		{
			ID: "fdescfs", Name: "crash restarts with published ports (fdescfs on /dev/fd)", Engine: "podman", HostOnly: true,
			Probe:    fdescProbe("/dev/fd"),
			Install:  mountFdesc("/dev/fd", "/etc/fstab"),
			Commands: fdescCommandsFor("/dev/fd", "/etc/fstab"),
			Action:   "Mount fdescfs on /dev/fd",
			Why:      "conmon holds a container's published ports and closes them when the container exits, finding them through /dev/fd. Without fdescfs mounted there, a crashed container that publishes a port is never restarted: the restart finds its own port still taken.",
			Fix:      strings.Join(fdescCommandsFor("/dev/fd", "/etc/fstab"), "\n"),
		},
		{
			ID: "ocijail", Name: "ocijail runtime", Engine: "podman", HostOnly: true,
			Probe: ocijailProbe,
			Why:   "The OCI runtime that turns a container into a FreeBSD jail; podman cannot start anything without it.",
			Fix:   "pkg install -y ocijail\n# already installed but older than 0.6.0?\npkg upgrade -y ocijail",
			Pkg:   map[string]string{"freebsd": "ocijail"},
			Installed: func() bool {
				_, err := exec.LookPath("ocijail")
				return err == nil
			},
		},
		{
			ID: "epair", Name: "LAN networks (epair plugin)", Engine: "podman", HostOnly: true,
			Group: "networking", Optional: true,
			Probe:    epairProbe,
			Install:  installEpair,
			Commands: epairCommands(),
			Action:   "Download the cni-epair plugin (" + epairVersion + ")",
			Why:      "The CNI plugin that gives a container its own address on your LAN instead of a port published on the host. Optional: stacks run without it, but no podman network can hand out a LAN address. appjail does not use it -- it makes its own epair.",
			Fix:      "# not in the ports tree yet; fjord's Install button does this too:\nfetch -o /usr/local/libexec/cni/epair " + epairURL + "\nchmod 755 /usr/local/libexec/cni/epair",
		},
		{
			ID: "dnsname", Name: "container name resolution (dnsname plugin)", Engine: "podman", HostOnly: true,
			Group: "networking",
			Probe: dnsnameProbe,
			Why:   "Without it, containers on the same network cannot resolve each other by name -- a stack's app looks up its database, gets nothing, and crash-loops with the networking apparently fine. Every multi-service app needs it unless its parts address each other by IP.",
			Fix:   "pkg install -y cni-dnsname",
			Pkg:   map[string]string{"freebsd": "cni-dnsname"},
		},
		{
			ID: "dhcp-default", Name: "host DHCP stays off container interfaces", HostOnly: true,
			Group:    "networking",
			Probe:    defaultDHCPProbe,
			Install:  installDefaultDHCP,
			Commands: defaultDHCPCommands(),
			Action:   "Name the host's own NIC in rc.conf instead of every interface",
			Why:      "With ifconfig_DEFAULT=\"DHCP\" in rc.conf (FreeBSD's VM images ship it), devd runs dhclient on every interface that appears -- each container's and jail's epair too. The host then takes LAN leases on them, and the router hands out addresses nobody is using.",
			FixFunc:  func() string { return strings.Join(defaultDHCPCommands(), "\n") },
		},
		appjailDNSCheck(),
		{
			ID: "appjail-git", Name: "git, for makejails on GitHub", Engine: "appjail", HostOnly: true,
			Group: "extras", Optional: true,
			Probe: appjailGitProbe(stacksDir(cfg)),
			Why:   "A director service with makejail: gh+Owner/repo (every AppJail-makejails README) is cloned from GitHub when it builds. Without git the build fails with \"git(1) is not installed\" and the jail is never created.",
			Fix:   "pkg install -y git",
		},
		{
			ID: "appjail-secrets", Name: "rage-encryption, for AppJail secrets", Engine: "appjail", HostOnly: true,
			Group: "extras", Optional: true,
			Probe: appjailSecretsProbe(stacksDir(cfg)),
			Why:   "A director service with secret: mounts AppJail secrets, which are encrypted with rage. The package is rage-encryption: `pkg install rage` installs an unrelated video player.",
			Fix:   "pkg install -y rage-encryption\nappjail secrets init",
		},
		{
			ID: "timezone", Name: "host timezone", HostOnly: true,
			Probe:    localtimeProbe("/etc/localtime"),
			Install:  setZone(zone),
			Commands: []string{"tzsetup " + zone},
			Action:   "Set the timezone to " + zone,
			Why:      "Containers, AppJail jails, and scheduled tasks inherit the host timezone. FreeBSD VM images ship without /etc/localtime, which leaves apps on UTC and stops AppJail from starting jails. For another zone, run `tzsetup` on its own or set one in Settings.",
			// Never the bare tzsetup: its menu eats the rest of a pasted block.
			Fix: "tzsetup " + zone,
		},
		{
			ID: "pf", Name: "pf firewall", Engine: "podman",
			Group:    "firewall",
			Probe:    pfProbe,
			Install:  installPf,
			Commands: pfCommands(),
			Action:   "Add podman's rules to /etc/pf.conf and load them",
			Why:      "podman's bridge networking publishes ports through pf's rdr/nat anchors. If they aren't loaded, containers start fine but their published ports hang. Host-network stacks don't need this.",
			Fix:      pfFix(),
		},
		pfLocalCheck(),
		{
			// Engine "" so it always shows -- the appjail engine is optional
			// but its version affects which apps run there.
			ID: "appjail", Name: "AppJail engine",
			Probe: appjailProbe,
			Why:   "Optional second engine: runs apps as native FreeBSD jails from the same OCI images, orchestrated by appjail-director. 5.5.0+ is needed for kernel modules, secrets and full OCI support.",
			Fix:   "pkg install -y appjail sysutils/py-director\n# older than 5.5.0? quarterly packages can lag behind; newer is in the\n# latest package branch, or: make -C /usr/ports/sysutils/appjail install clean",
			Pkg:   map[string]string{"freebsd": "appjail sysutils/py-director"},
			Installed: func() bool {
				_, a := exec.LookPath("appjail")
				_, d := exec.LookPath("appjail-director")
				return a == nil && d == nil
			},
		},
		rootCheck(cfg.FjordRoot),
		storageLowCheck(cfg.FjordRoot),
		fjorddOutdatedCheck("service fjordd restart"),
		hostnameTakenCheck(),
		appjailPfCheck(),
		linuxulatorCheck(),
		gpuCheck(),
	}
	if backend == "netavark" {
		checks = forNetavark(checks, dnsPath)
	}
	if chk, ok := appDataZFSCheck(cfg.AppData); ok {
		checks = append(checks, chk)
	}
	return platformInfo{os: "freebsd", mode: mode, canInstall: pkgErr == nil, checks: checks}
}

// podmanNetBackend is podman's network backend and its DNS server's path;
// tests replace it.
var podmanNetBackend = func() (backend, dnsPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return podman.NetworkBackendInfo(ctx)
}

// forNetavark turns the podman network checks into what the netavark backend
// needs: its own pf anchors, aardvark-dns for names, and no epair plugin (a
// CNI plugin netavark never loads).
func forNetavark(checks []Check, dnsPath string) []Check {
	out := checks[:0:0]
	for _, c := range checks {
		switch c.ID {
		case "epair":
			continue
		case "dnsname":
			c.Name = "container name resolution (aardvark-dns)"
			c.Probe = aardvarkProbe(dnsPath)
			c.Fix = "pkg install -y aardvark-dns"
			c.Pkg = map[string]string{"freebsd": "aardvark-dns"}
		case "pf":
			rules := netavarkPfRules()
			c.Probe = netavarkPfProbe
			c.Install = installPfRules(rules)
			c.Commands = pfCommandsFor(rules)
			c.Why = "podman's bridge networking gives containers outbound NAT and publishes their ports through pf anchors that netavark fills. If the anchors are not in the loaded ruleset, containers start fine but reach nothing and their published ports hang. Host-network stacks don't need this."
			c.Fix = netavarkPfFix()
		}
		out = append(out, c)
		if c.ID == "dnsname" {
			out = append(out, dnsPortCheck())
		}
	}
	return out
}

// aardvarkProbe reports whether podman can resolve container names under
// netavark: it starts aardvark-dns for every network that has DNS on.
func aardvarkProbe(dnsPath string) func(context.Context) (Status, string) {
	return func(context.Context) (Status, string) {
		paths := []string{"/usr/local/libexec/podman/aardvark-dns", "/usr/local/bin/aardvark-dns"}
		if dnsPath != "" {
			paths = append([]string{dnsPath}, paths...)
		}
		for _, p := range paths {
			if _, err := os.Stat(p); err == nil {
				return OK, "installed"
			}
		}
		return Warn, "not installed -- services in a stack cannot find each other by name"
	}
}

// netavarkPfRules are the pf.conf lines netavark's pf driver needs: its
// three anchors. It does its own NAT inside them and keeps its tables there
// too, so there is no line per host interface and no table line.
func netavarkPfRules() []string {
	return []string{
		`nat-anchor "netavark/*"`,
		`rdr-anchor "netavark/*"`,
		`anchor "netavark/*"`,
	}
}

// netavarkPfMissing names what netavark needs that the loaded ruleset lacks,
// given `pfctl -s nat` and `-s rules`.
func netavarkPfMissing(nat, rules string) []string {
	var miss []string
	for _, a := range []string{`nat-anchor "netavark/*"`, `rdr-anchor "netavark/*"`} {
		if !strings.Contains(nat, a) {
			miss = append(miss, a)
		}
	}
	hasAnchor := false
	for _, l := range strings.Split(rules, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), `anchor "netavark/*"`) {
			hasAnchor = true
		}
	}
	if !hasAnchor {
		miss = append(miss, `anchor "netavark/*"`)
	}
	return miss
}

// netavarkPfProbe is pfProbe for the netavark backend.
func netavarkPfProbe(ctx context.Context) (Status, string) {
	if st, msg, up := pfUp(ctx); !up {
		return st, msg
	}
	nat, err := exec.CommandContext(ctx, "pfctl", "-s", "nat").Output()
	if err != nil {
		return Unknown, "pf loaded; cannot read the ruleset to verify container anchors (pfctl needs root)"
	}
	rules, _ := exec.CommandContext(ctx, "pfctl", "-s", "rules").Output()
	if miss := netavarkPfMissing(string(nat), string(rules)); len(miss) > 0 {
		return Warn, "pf is loaded but the active ruleset lacks " + strings.Join(miss, ", ") +
			" -- containers reach nothing outside or their published ports hang; reload pf.conf"
	}
	return OK, "pf loaded, netavark anchors active"
}

// netavarkPfFix is pfFix for the netavark backend.
func netavarkPfFix() string {
	rules := netavarkPfRules()
	conf, _ := os.ReadFile("/etc/pf.conf")
	if _, added := pfInsert(string(conf), rules); len(added) == 0 {
		return "# /etc/pf.conf already has netavark's anchors; they are just not loaded\n" +
			pfValidate +
			"pfctl -f /etc/pf.conf\n" +
			"# pf not enabled at all?\n" +
			"sysrc pf_enable=YES\n" +
			"service pf start\n" +
			"# after a `service pf restart` or `pfctl -F all`, running containers get their rules back with:\n" +
			"/usr/local/libexec/podman/netavark --config /var/run/containers/networks firewall-reload"
	}
	return "# /etc/pf.conf is missing netavark's anchors -- add them once\n" +
		pfInsertSnippet(rules, "/etc/pf.conf") + pfValidate +
		"sysrc pf_enable=YES\n" +
		"service pf start\n" +
		"# and load them now: `service pf start` does nothing if pf was already up\n" +
		"pfctl -f /etc/pf.conf"
}

// appjailPfCheck is the pf-anchors check for AppJail's virtual networks.
func appjailPfCheck() Check {
	return Check{
		ID: "appjail-pf", Name: "pf anchors for AppJail", Engine: "appjail", Group: "firewall",
		Probe:    appjailPfProbe,
		Install:  installPfRules(appjailPfRules()),
		Commands: appjailPfCommands(),
		Action:   "Add AppJail's anchors to /etc/pf.conf and load them",
		Why:      "AppJail gives each jail a virtual-network address and NATs it through pf's appjail-nat/appjail-rdr anchors. Without them every jail on a virtual network fails to create (\"The nat command requires appjail-nat/jail/* ...\"). Host-network jails don't need this.",
		Fix:      appjailPfFix(),
	}
}

// pfFix is the pf remediation, built from what /etc/pf.conf actually
// contains: if podman's cni-rdr anchors are already there the rules were only
// flushed or pf is off, so the fix is a reload/enable; if they're missing, the
// fix is the exact lines to add (with this host's default-route interface),
// then enable -- "reload pf" is no help to someone who never had the rules.
func pfFix() string {
	ifaces := natIfaces()
	rules := podmanPfRules(ifaces)
	which := "containers leave by " + strings.Join(ifaces, " and ") + ", the interfaces with an address"
	conf, _ := os.ReadFile("/etc/pf.conf")
	if strings.Contains(string(conf), "cni-rdr") {
		if miss := missingNat(string(conf), ifaces); len(miss) > 0 {
			var add []string
			for _, ifc := range miss {
				add = append(add, natRule(ifc))
			}
			return "# /etc/pf.conf NATs containers out of only some of this host's networks -- add " + strings.Join(miss, ", ") + "\n" +
				pfInsertSnippet(add, "/etc/pf.conf") + pfValidate +
				"sysrc pf_enable=YES\n" +
				"service pf start\n" +
				"# and load them now: `service pf start` does nothing if pf was already up\n" +
				"pfctl -f /etc/pf.conf"
		}
		// The lines are shown as comments here so pasting the block can't
		// append a second copy.
		s := "# /etc/pf.conf already has podman's anchors; it must contain these (" + which + "):\n"
		for _, r := range rules {
			s += "#   " + r + "\n"
		}
		return s +
			"# they are just not loaded -- validate, then reload the ruleset\n" +
			pfValidate +
			"pfctl -f /etc/pf.conf\n" +
			"# pf not enabled at all?\n" +
			"sysrc pf_enable=YES\n" +
			"service pf start"
	}
	return "# /etc/pf.conf is missing podman's anchors -- add them once (" + which + ")\n" +
		pfInsertSnippet(rules, "/etc/pf.conf") + pfValidate +
		"sysrc pf_enable=YES\n" +
		"service pf start\n" +
		"# and load them now: `service pf start` does nothing if pf was already up\n" +
		"pfctl -f /etc/pf.conf"
}

// podmanPfRules are the pf.conf lines podman's bridge networks need: the
// anchors its CNI plugins fill, and NAT out of each of the host's networks.
func podmanPfRules(ifaces []string) []string {
	rules := []string{
		`rdr-anchor "cni-rdr/*"`,
		`nat-anchor "cni-rdr/*"`,
		`table <cni-nat>`,
	}
	for _, ifc := range ifaces {
		rules = append(rules, natRule(ifc))
	}
	return rules
}

// pfCommands are what installPf runs, for the setup page.
func pfCommands() []string { return pfCommandsFor(podmanPfRules(natIfaces())) }

func pfCommandsFor(rules []string) []string {
	cmds := []string{"# add to /etc/pf.conf, before its filter rules, whichever of these it lacks:"}
	for _, r := range rules {
		cmds = append(cmds, "#   "+r)
	}
	cmds = append(cmds, pfValidate[:len(pfValidate)-1], "sysrc pf_enable=YES", "service pf start   # or, with pf already up: pfctl -f /etc/pf.conf",
		"# so a published port also answers from this host itself:")
	return append(cmds, pfLocalCommands...)
}

// installPf is the pf check's Fix run for the operator: the lines /etc/pf.conf
// lacks go in (before the filter rules), the result is validated before it
// replaces the file, and the ruleset is loaded -- by `service pf start` on a
// host that never ran pf, by a reload where pf is up, since starting pf
// again flushes its state table and every connection through it with it.
func installPf(ctx context.Context, w io.Writer) error {
	return installPfRules(podmanPfRules(natIfaces()))(ctx, w)
}

// installPfRules is installPf for one backend's rules.
func installPfRules(rules []string) func(context.Context, io.Writer) error {
	return func(ctx context.Context, w io.Writer) error { return installPfLines(ctx, w, rules) }
}

func installPfLines(ctx context.Context, w io.Writer, rules []string) error {
	const path = "/etc/pf.conf"
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	conf, added := pfInsert(string(b), rules)
	candidate := path
	if len(added) > 0 {
		candidate = path + ".new"
		fmt.Fprintf(w, "$ # adding to %s:\n", path)
		for _, r := range added {
			fmt.Fprintf(w, "$ #   %s\n", r)
		}
		if err := os.WriteFile(candidate, []byte(conf), 0o644); err != nil {
			return err
		}
	}
	if err := runShown(ctx, w, nil, "kldload", "-n", "pf"); err != nil {
		os.Remove(path + ".new")
		return err
	}
	if err := runShown(ctx, w, nil, "pfctl", "-nf", candidate); err != nil {
		os.Remove(path + ".new")
		return fmt.Errorf("%s would not load, so it was left as it is: %v", path, err)
	}
	if candidate != path {
		// What was there, kept beside it: the file is the operator's.
		if len(b) > 0 {
			fmt.Fprintf(w, "$ cp %s %s.before-fjord\n", path, path)
			if err := os.WriteFile(path+".before-fjord", b, 0o644); err != nil {
				os.Remove(candidate)
				return err
			}
		}
		fmt.Fprintf(w, "$ mv %s %s\n", candidate, path)
		if err := os.Rename(candidate, path); err != nil {
			return err
		}
	}
	if err := runShown(ctx, w, nil, "sysrc", "pf_enable=YES"); err != nil {
		return err
	}
	if pfEnabled(ctx) {
		err = runShown(ctx, w, nil, "pfctl", "-f", path)
	} else {
		err = runShown(ctx, w, nil, "service", "pf", "start")
	}
	if err != nil {
		return err
	}
	// Nobody pressed anything and the file had the operator's own rules:
	// whether those also apply to the host's own traffic is theirs to say.
	if unattended(ctx) && len(b) > 0 {
		return nil
	}
	return pfLocalOn(ctx, w)
}

// pfEnabled: pf is loaded and switched on (pfctl -e), not just present.
func pfEnabled(ctx context.Context) bool {
	return strings.Contains(run(ctx, "pfctl", "-s", "info"), "Status: Enabled")
}

// defaultDHCPCommands are what installDefaultDHCP runs: the default route's
// interface gets what ifconfig_DEFAULT had, and DEFAULT goes.
func defaultDHCPCommands() []string {
	nic := defaultIface()
	if nic == "" {
		nic = "<nic>"
	}
	value := strings.TrimSpace(firstLine(run(context.Background(), "sysrc", "-n", "ifconfig_DEFAULT")))
	if value == "" {
		value = "DHCP"
	}
	return []string{
		"# name the host's own NIC instead of DEFAULT (see `route -n get default`):",
		"sysrc ifconfig_" + nic + "=\"" + value + "\"",
		"sysrc -x ifconfig_DEFAULT",
	}
}

// installDefaultDHCP is the dhcp-default check's Fix run for the operator. A
// NIC that rc.conf already names keeps its own line; only DEFAULT is removed.
func installDefaultDHCP(ctx context.Context, w io.Writer) error {
	nic := defaultIface()
	if nic == "" {
		return fmt.Errorf("no default route, so no interface to name in rc.conf: set ifconfig_<nic> by hand, then remove ifconfig_DEFAULT")
	}
	value := strings.TrimSpace(firstLine(run(ctx, "sysrc", "-n", "ifconfig_DEFAULT")))
	if value == "" {
		return nil
	}
	if strings.TrimSpace(run(ctx, "sysrc", "-n", "ifconfig_"+nic)) == "" {
		if err := runShown(ctx, w, nil, "sysrc", "ifconfig_"+nic+"="+value); err != nil {
			return err
		}
	}
	return runShown(ctx, w, nil, "sysrc", "-x", "ifconfig_DEFAULT")
}

// pfInsertSnippet returns shell that adds translation rules to /etc/pf.conf in
// the right place: before the first filter rule (pass/block/match/antispoof/
// anchor), or at the end when there are none. pf rejects the whole file when a
// nat/rdr anchor follows a filter rule ("Rules must be in order") and the rc
// script then leaves pf running with NOTHING loaded -- appending at the end
// did exactly that on a host with pass rules. The load is validated first so
// a mistake is shown instead of silently unloading the firewall.
//
// A fresh host has no pf.conf at all: awk cannot read it, the && skips the mv,
// and every later line fails on the missing file. touch makes it an empty one,
// which awk ends up appending to -- and makes the podman and AppJail snippets
// safe to paste in either order.
//
// Only lines the file lacks are added, so pasting it again changes nothing
// (an earlier version appended every line on each run: six copies after a few
// tries), and a file with some of the lines gets just the rest.
func pfInsertSnippet(rules []string, path string) string {
	add := strings.ReplaceAll(strings.Join(rules, "\\n"), "'", "'\\''")
	return "touch " + path + "\n" +
		"awk -v add='" + add + "' '\n" +
		"  BEGIN { n = split(add, want, \"\\n\") }\n" +
		"  { have[$0] = 1; line[NR] = $0 }\n" +
		"  END {\n" +
		"    for (i = 1; i <= n; i++) if (!(want[i] in have)) miss = miss want[i] \"\\n\"\n" +
		"    for (j = 1; j <= NR; j++) {\n" +
		"      if (miss != \"\" && line[j] ~ /^(pass|block|match|antispoof|anchor)[[:space:]]/) { printf \"%s\", miss; miss = \"\" }\n" +
		"      print line[j]\n" +
		"    }\n" +
		"    printf \"%s\", miss\n" +
		"  }' " + path + " > " + path + ".new && mv " + path + ".new " + path + "\n"
}

// pfValidate checks /etc/pf.conf before it is loaded. pfctl needs the pf
// module even for -n ("Failed to open netlink" on 15.x), and on a host that
// never ran pf it is not loaded until `service pf start`.
const pfValidate = "kldload -n pf\n" +
	"pfctl -nf /etc/pf.conf   # validate before loading\n"

// kldLoaded asks kldstat whether a module is loaded. A kldstat the doctor's
// deadline killed is no answer: it read as "pf is not loaded" on a host
// whose pf was up.
func kldLoaded(ctx context.Context, mod string) (bool, error) {
	err := exec.CommandContext(ctx, "kldstat", "-q", "-m", mod).Run()
	if ctx.Err() != nil {
		return false, fmt.Errorf("could not check %s in time", mod)
	}
	return err == nil, nil
}

// appjailPfProbe checks pf carries AppJail's NAT/rdr anchors, which its
// virtual-network jails need (the appjail-director default). Mirrors pfProbe.
func appjailPfProbe(ctx context.Context) (Status, string) {
	if _, err := exec.LookPath("kldstat"); err != nil {
		return Unknown, "kldstat not available here to check pf"
	}
	if pfLoaded, err := kldLoaded(ctx, "pf"); err != nil {
		return Unknown, err.Error()
	} else if !pfLoaded {
		return Warn, "pf is not loaded -- virtual-network jails cannot be created; host-network jails are unaffected"
	}
	if !pfEnabled(ctx) {
		return Warn, "pf is loaded but disabled -- virtual-network jails fail to create; enable pf (service pf start)"
	}
	out, err := exec.CommandContext(ctx, "pfctl", "-s", "nat").Output()
	if err != nil {
		return Unknown, "pf loaded; cannot read the ruleset to verify the appjail anchors (pfctl needs root)"
	}
	if !strings.Contains(string(out), "appjail-nat") {
		return Warn, "pf is loaded but the appjail-nat anchors are not in the active ruleset -- creating a jail fails with \"The nat command requires appjail-nat/jail/* ...\""
	}
	return OK, "pf loaded, appjail-nat anchors active"
}

// appjailPfRules are the pf.conf lines AppJail's virtual networks need (the
// daemonless.io quick-start ones). AppJail fills the anchors itself.
func appjailPfRules() []string {
	return []string{
		`nat-anchor "appjail-nat/jail/*"`,
		`nat-anchor "appjail-nat/network/*"`,
		`rdr-anchor "appjail-rdr/*"`,
	}
}

// appjailPfCommands is what the Fix runs, shown before it does.
func appjailPfCommands() []string {
	cmds := []string{"# add to /etc/pf.conf, before its filter rules, whichever of these it lacks:"}
	for _, r := range appjailPfRules() {
		cmds = append(cmds, "#   "+r)
	}
	return append(cmds, pfValidate[:len(pfValidate)-1], "sysrc pf_enable=YES", "service pf start   # or, with pf already up: pfctl -f /etc/pf.conf")
}

// appjailPfFix is the remediation for appjailPfProbe, built from what
// /etc/pf.conf contains: reload when the anchors are there, else the exact
// lines to add.
func appjailPfFix() string {
	rules := appjailPfRules()
	conf, _ := os.ReadFile("/etc/pf.conf")
	if strings.Contains(string(conf), "appjail-nat") {
		s := "# /etc/pf.conf already has AppJail's anchors; it must contain these:\n"
		for _, r := range rules {
			s += "#   " + r + "\n"
		}
		return s + "# they are just not loaded -- validate, then reload the ruleset\n" + pfValidate + "pfctl -f /etc/pf.conf\n# harmless if pf is already enabled and running:\nsysrc pf_enable=YES\nservice pf start"
	}
	return "# /etc/pf.conf is missing AppJail's anchors -- add them once\n" +
		pfInsertSnippet(rules, "/etc/pf.conf") + pfValidate +
		"sysrc pf_enable=YES\nservice pf start\n# and load them now: `service pf start` does nothing if pf was already up\npfctl -f /etc/pf.conf"
}

// defaultIface returns the interface carrying the default route (the one
// podman's NAT should masquerade behind), or a placeholder to edit.
func defaultIface() string {
	out, err := exec.Command("route", "-n", "get", "default").Output()
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[0] == "interface:" {
				return f[1]
			}
		}
	}
	return "$ext_if"
}

// appjailProbe reports the appjail engine's readiness. It's optional (podman
// is the default), so "not installed" is neutral (Unknown); an installed but
// pre-5.5.0 appjail Warns since it runs simple apps but lacks the OCI maturity
// (load-kld, secrets) that advanced apps need.
func appjailProbe(ctx context.Context) (Status, string) {
	if _, err := exec.LookPath("appjail"); err != nil {
		return Unknown, "not installed (optional -- enables the appjail engine)"
	}
	// fjord runs appjail stacks through appjail-director (sysutils/py-director);
	// appjail alone gets the engine listed but every Start fails.
	if _, err := exec.LookPath("appjail-director"); err != nil {
		return Warn, "appjail installed but appjail-director is missing -- the appjail engine stays disabled until it is"
	}
	ver := appjail.Version() // memoized; `appjail version` itself takes seconds
	if ver == "" {
		return Warn, "installed but its version could not be read"
	}
	if versionBelow(ver, 5, 5) {
		return Warn, "AppJail " + ver + " -- 5.5.0+ recommended; older may not run kernel-module apps, secrets, or every OCI app"
	}
	return OK, ver
}

// ocijailProbe checks the ocijail OCI runtime is present and >= 0.6.0. podman
// can't run a container without it, so missing Fails; older Warns. (The umask
// leak once given as the reason was fixed in 0.6.1, and only ever hit `podman
// build`: `podman run`, all fjord does, writes umask 022 into the config.)
// epairProbe reports the LAN-network plugin. Warn, never Fail: a host without
// it runs every stack perfectly well on published ports -- it just cannot give
// one an address of its own.
func epairProbe(ctx context.Context) (Status, string) {
	return epairProbeAt(ctx, epairDest)
}

func epairProbeAt(ctx context.Context, path string) (Status, string) {
	if _, err := os.Stat(path); err != nil {
		return Warn, "not installed -- containers can only use published ports"
	}
	// Installed: say whether it can take a DHCP lease, because a network on a
	// segment with a DHCP server is the common case and an older plugin
	// silently cannot do it.
	cmd := exec.CommandContext(ctx, path)
	cmd.Env = append(os.Environ(), "CNI_COMMAND=FEATURES")
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), "dhcp") {
		return OK, "installed; no DHCP support -- networks on it need an address range"
	}
	// FEATURES is the same before and after the fix: only the plugin's own
	// dhclient config says whether a lease carries the container's name.
	if b, err := os.ReadFile(path); err == nil && !strings.Contains(string(b), "send host-name") {
		return Warn, "installed, but an old version: each container's DHCP lease is registered under this host's name, so your router can move the host's own name to a container -- update it to " + epairVersion
	}
	return OK, "installed, with DHCP support"
}

func ocijailProbe(ctx context.Context) (Status, string) {
	if _, err := exec.LookPath("ocijail"); err != nil {
		return Fail, "ocijail not found in PATH"
	}
	ver := ocijailVersion(ctx)
	if ver == "" {
		return Warn, "installed, but its version could not be read -- 0.6.0 or newer required"
	}
	if versionBelow(ver, 0, 6, 0) {
		return Warn, "ocijail " + ver + " -- 0.6.0 or newer required"
	}
	return OK, "ocijail " + ver
}

// ocijailVersion returns the runtime's dotted version ("0.6.1") or "" if it
// can't be read. pkg's database is asked first: the binary's own
// `ocijail --version` string lags releases (0.6.1 still prints "0.6.0"), so a
// current package could otherwise read as below minimum. The CLI is the
// fallback for a non-pkg install.
func ocijailVersion(ctx context.Context) string {
	if out, err := exec.CommandContext(ctx, "pkg", "query", "%v", "ocijail").Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			return strings.SplitN(v, "_", 2)[0] // drop the port revision
		}
	}
	out, err := exec.CommandContext(ctx, "ocijail", "--version").Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	for i := len(fields) - 1; i >= 0; i-- {
		if f := fields[i]; f != "" && f[0] >= '0' && f[0] <= '9' {
			return f
		}
	}
	return ""
}

// versionBelow reports whether dotted version v is older than major.minor.
func versionBelow(v string, want ...int) bool {
	parts := strings.Split(v, ".")
	num := func(s string) int {
		n := 0
		for _, c := range s {
			if c < '0' || c > '9' {
				break
			}
			n = n*10 + int(c-'0')
		}
		return n
	}
	if len(parts) == 0 || parts[0] == "" {
		return false // unknown version -> don't warn
	}
	// As many parts as asked for; a missing part counts as 0.
	for i, w := range want {
		got := 0
		if i < len(parts) {
			got = num(parts[i])
		}
		if got != w {
			return got < w
		}
	}
	return false
}

// pfProbe reports pf readiness in two layers: the module, then the container
// rdr anchors in the ACTIVE nat ruleset. The second is the treacherous one --
// podman writes correct per-container rdr rules into its anchors, but if the
// main ruleset was flushed (observed after a reboot) nothing evaluates them
// and every published bridge port silently blackholes while "pf loaded" still
// reads true. Warn, not fail: host-network stacks run fine without pf.
func pfProbe(ctx context.Context) (Status, string) {
	if st, msg, up := pfUp(ctx); !up {
		return st, msg
	}
	out, err := exec.CommandContext(ctx, "pfctl", "-s", "nat").Output()
	if err != nil {
		return Unknown, "pf loaded; cannot read the ruleset to verify container anchors (pfctl needs root)"
	}
	if !strings.Contains(string(out), "cni-rdr") && !strings.Contains(string(out), "netavark") {
		return Warn, "pf is loaded but the container rdr anchors are not in the active ruleset -- published bridge ports will hang; reload pf.conf"
	}
	if miss := missingNat(string(out), natIfaces()); len(miss) > 0 {
		return Warn, "bridge-network containers are not NATed out of " + strings.Join(miss, ", ") +
			" -- anything they reach that way (the LAN, its DNS server) never answers"
	}
	return OK, "pf loaded, container rdr anchors active"
}

// pfUp says pf is loaded and enabled; when it is not, the status and message
// to report.
func pfUp(ctx context.Context) (Status, string, bool) {
	if _, err := exec.LookPath("kldstat"); err != nil {
		return Unknown, "kldstat not available here to check pf", false
	}
	if pfLoaded, err := kldLoaded(ctx, "pf"); err != nil {
		return Unknown, err.Error(), false
	} else if !pfLoaded {
		return Warn, "pf is not loaded -- bridge-network stacks will fail; host-network stacks are unaffected", false
	}
	// `service pf stop` disables pf and leaves the ruleset in place: loaded
	// rules with pf off publish nothing.
	if !pfEnabled(ctx) {
		return Warn, "pf is loaded but disabled -- published bridge ports will hang; enable pf (service pf start)", false
	}
	return OK, "", true
}

// natIfaces are the interfaces bridge-network containers can leave by: every
// one with an IPv4 address, the default route's first. NAT on the default
// route's interface alone broke a two-network host completely: traffic to the
// other network (its DNS server included) left un-NATed and was never answered.
func natIfaces() []string {
	ifaces, err := ipv4InterfaceNames()
	if err != nil {
		return []string{defaultIface()}
	}
	var skip []string
	if _, err := exec.LookPath("appjail"); err == nil {
		// AppJail names each virtual network's bridge after the network.
		nets, _ := exec.Command("appjail", "network", "list", "-HIp", "name").Output()
		skip = strings.Fields(string(nets))
	}
	if got := natCandidates(ifaces, defaultIface(), skip); len(got) > 0 {
		return got
	}
	return []string{defaultIface()}
}

// ipv4InterfaceNames lists host interfaces holding at least one IPv4 address
// via net.Interfaces() instead of shelling out to `ifconfig -l inet`.
func ipv4InterfaceNames() ([]string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ifc := range ifaces {
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
				names = append(names, ifc.Name)
				break
			}
		}
	}
	return names, nil
}

// natCandidates keeps the host's own interfaces -- not loopback, pf's, or the
// bridges, epairs and vnets that belong to containers and jails -- with def
// first.
func natCandidates(ifaces []string, def string, skip []string) []string {
	var out []string
	for _, ifc := range ifaces {
		if slices.Contains(skip, ifc) {
			continue
		}
		own := true
		for _, p := range []string{"lo", "cni-", "podman", "epair", "vnet", "pflog", "pfsync"} {
			if strings.HasPrefix(ifc, p) {
				own = false
			}
		}
		if !own {
			continue
		}
		if ifc == def {
			out = append([]string{ifc}, out...)
		} else {
			out = append(out, ifc)
		}
	}
	return out
}

func natRule(ifc string) string {
	return "nat on " + ifc + " inet from <cni-nat> to any -> (" + ifc + ")"
}

// missingNat are the interfaces with no "nat on <ifc>" line naming <cni-nat>
// (the host's own nat rules on it don't count).
func missingNat(rules string, ifaces []string) []string {
	lines := strings.Split(rules, "\n")
	var miss []string
	for _, ifc := range ifaces {
		found := false
		for _, l := range lines {
			if strings.Contains(l, "nat on "+ifc+" ") && strings.Contains(l, "<cni-nat>") {
				found = true
				break
			}
		}
		if !found {
			miss = append(miss, ifc)
		}
	}
	return miss
}

// dnsnameProbe reports whether podman can resolve container names.
//
// The plugin is what writes a per-network dnsmasq and points the containers at
// it. Without it they get the HOST's resolver, so "database" resolves to
// whatever the LAN says -- usually nothing -- and a multi-service stack fails
// in a way that looks like the app rather than the host.
func dnsnameProbe(ctx context.Context) (Status, string) {
	for _, dir := range []string{"/usr/local/libexec/cni", "/usr/libexec/cni"} {
		if _, err := os.Stat(filepath.Join(dir, "dnsname")); err == nil {
			return OK, "installed"
		}
	}
	return Warn, "not installed -- services in a stack cannot find each other by name"
}

// appjailDNSMasqConf is the dnsmasq config appjail ships: addn-hosts on the
// file appjail-dns writes, so jail names resolve -- but on every interface,
// and only through OpenDNS. fjord writes its own (appjail.DNSConf).
const appjailDNSMasqConf = appjail.StockDNSConf

// runsWith says dnsmasq is set to (rc var) or running with (command line)
// the given config.
func runsWith(conf, rcConf, args string) bool {
	return rcConf == conf || strings.Contains(args, conf)
}

// appjailDNSCheck is jail name resolution. Its button installs dnsmasq if it
// must, writes fjord's config for the AppJail networks there are, points
// dnsmasq at it and starts appjail-dns: one click on a bare host. A dnsmasq
// running with a config fjord did not write is someone's, and left alone
// (no button; the fix says what fjord would do).
func appjailDNSCheck() Check {
	return Check{
		ID: "appjail-dns", Name: "jail name resolution (appjail-dns + dnsmasq)", Engine: "appjail", HostOnly: true,
		Group:    "networking",
		Probe:    appjailDNSProbe,
		Install:  setupJailDNS,
		Commands: jailDNSCommands,
		Action:   "Set up jail name resolution",
		Installed: func() bool {
			ctx := context.Background()
			conf := strings.TrimSpace(firstLine(run(ctx, "sysrc", "-n", "dnsmasq_conf")))
			return exec.CommandContext(ctx, "service", "dnsmasq", "status").Run() == nil && foreignDNSConf(conf)
		},
		Why: "Jails on one network find each other by name only when appjail-dns writes the names and dnsmasq answers them. appjail-dns alone only keeps a hosts file, so it \"runs\" while no jail finds another. fjord's dnsmasq config answers only on the AppJail networks (appjail's own answers on every interface, the LAN included) and asks this host's resolvers for everything else, so jails keep the LAN's names.",
		FixFunc: func() string {
			return "pkg install -y dnsmasq\nmkdir -p " + filepath.Dir(appjail.DNSConf) + "\ncat > " + appjail.DNSConf + " <<'EOF'\n" +
				appjail.DNSConfBody(context.Background()) + "EOF\n" + strings.Join(jailDNSCommands[2:], "\n")
		},
	}
}

// jailDNSCommands are what the button runs, for the setup page.
var jailDNSCommands = []string{
	"pkg install -y dnsmasq",
	"# write " + appjail.DNSConf + " (the AppJail networks' bridges)",
	"sysrc dnsmasq_enable=YES",
	"sysrc dnsmasq_conf=" + appjail.DNSConf,
	"service dnsmasq restart",
	"sysrc appjail_dns_enable=YES",
	"service appjail-dns restart",
}

// foreignDNSConf says a dnsmasq config is neither appjail's nor fjord's: the
// operator's own, which fjord does not touch. Empty is dnsmasq's default
// file, also the operator's.
func foreignDNSConf(conf string) bool {
	return conf != appjailDNSMasqConf && conf != appjail.DNSConf
}

func setupJailDNS(ctx context.Context, w io.Writer) error {
	conf := strings.TrimSpace(firstLine(run(ctx, "sysrc", "-n", "dnsmasq_conf")))
	if exec.CommandContext(ctx, "service", "dnsmasq", "status").Run() == nil && foreignDNSConf(conf) {
		return fmt.Errorf("dnsmasq here runs with %s, not a config fjord or appjail wrote: fjord leaves it alone", cmp.Or(conf, "its default config"))
	}
	if _, err := os.Stat("/usr/local/sbin/dnsmasq"); err != nil {
		if err := pkgInstall(ctx, "dnsmasq", w); err != nil {
			return err
		}
	}
	fmt.Fprintf(w, "$ cat > %s\n", appjail.DNSConf)
	if _, err := appjail.WriteDNSConf(ctx); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"sysrc", "dnsmasq_enable=YES"},
		{"sysrc", "dnsmasq_conf=" + appjail.DNSConf},
		{"service", "dnsmasq", "restart"},
		{"sysrc", "appjail_dns_enable=YES"},
		{"service", "appjail-dns", "restart"},
	} {
		if err := runShown(ctx, w, nil, args[0], args[1:]...); err != nil {
			return err
		}
	}
	return nil
}

// appjailDNSProbe reports whether appjail's name resolution WORKS, which
// takes two services. appjail-dns(8) only keeps /var/tmp/appjail-hosts and
// runs a hook that reloads dnsmasq; dnsmasq with appjail's config is what
// answers. "appjail-dns is running" alone passed on fjordfresh and netlab
// with dnsmasq installed and stopped: a check that lied.
func appjailDNSProbe(ctx context.Context) (Status, string) {
	_, rcErr := os.Stat("/usr/local/etc/rc.d/appjail-dns")
	_, dnsmasqErr := os.Stat("/usr/local/sbin/dnsmasq")
	dnsmasqRunning := exec.CommandContext(ctx, "service", "dnsmasq", "status").Run() == nil
	appjailRunning := exec.CommandContext(ctx, "service", "appjail-dns", "status").Run() == nil
	// What dnsmasq was started with: the rc var, else the running command
	// line (a config set by hand still counts).
	conf := strings.TrimSpace(firstLine(run(ctx, "sysrc", "-n", "dnsmasq_conf")))
	args := strings.TrimSpace(run(ctx, "pgrep", "-fl", "dnsmasq"))
	resolved := ""
	if appjailRunning && !runsWith(appjail.DNSConf, conf, args) {
		resolved = probeAppjailDNSResolve(ctx)
	}
	return appjailDNSStatus(rcErr == nil, dnsmasqErr == nil, dnsmasqRunning, conf, args, appjailRunning, resolved)
}

// probeAppjailDNSResolve asks each AppJail virtualnet gateway's DNS server for
// <net>.appjail (written by appjail-dns). Returning a resolved name proves jail
// name resolution works regardless of which dnsmasq config or resolver answers.
func probeAppjailDNSResolve(ctx context.Context) string {
	for _, vn := range appjail.Virtualnets(ctx) {
		if vn.Name == "" || vn.Gateway == "" {
			continue
		}
		target := net.JoinHostPort(vn.Gateway, "53")
		r := &net.Resolver{
			PreferGo: true,
			Dial: func(dctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dctx, network, target)
			},
		}
		qctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		addrs, err := r.LookupHost(qctx, vn.Name+".appjail")
		cancel()
		if err == nil && len(addrs) > 0 {
			return vn.Name + ".appjail"
		}
	}
	return ""
}

// defaultDHCPProbe reads ifconfig_DEFAULT and the NIC the default route
// leaves by, so the fix can name it.
func defaultDHCPProbe(ctx context.Context) (Status, string) {
	value := strings.TrimSpace(firstLine(run(ctx, "sysrc", "-n", "ifconfig_DEFAULT")))
	nic := ""
	for _, line := range strings.Split(run(ctx, "route", "-n", "get", "default"), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && k == "interface" {
			nic = strings.TrimSpace(v)
		}
	}
	return defaultDHCPStatus(value, nic)
}

// defaultDHCPStatus: DHCP (or SYNCDHCP) on DEFAULT reaches every new
// interface; anything else, or nothing, is fine.
func defaultDHCPStatus(value, nic string) (Status, string) {
	if !strings.Contains(strings.ToUpper(value), "DHCP") {
		return OK, "ifconfig_DEFAULT does not use DHCP"
	}
	msg := fmt.Sprintf("rc.conf has ifconfig_DEFAULT=%q: the host runs dhclient on every container interface", value)
	if nic != "" {
		msg += fmt.Sprintf(" -- name %s instead: sysrc ifconfig_%s=%q; sysrc -x ifconfig_DEFAULT", nic, nic, value)
	}
	return Warn, msg
}

// appjailDNSStatus is the verdict from the facts, in the order an operator
// would fix them. Outcome-first: if appjail-dns is running and <net>.appjail
// resolves (or AppJail.setup's dnsmasq.conf is active), the check passes.
func appjailDNSStatus(installed, dnsmasqInstalled, dnsmasqRunning bool, dnsmasqConf, dnsmasqArgs string, appjailRunning bool, resolved string) (Status, string) {
	if appjailRunning && resolved != "" {
		return OK, fmt.Sprintf("running: %s resolves (fjord's bridge-scoped config is optional for split LAN DNS)", resolved)
	}
	switch {
	case !installed:
		return Warn, "appjail-dns is not installed -- jails cannot find each other by name"
	case !dnsmasqInstalled:
		return Warn, "dnsmasq is not installed -- appjail-dns only writes a hosts file, dnsmasq is what answers; jails cannot find each other by name"
	case !dnsmasqRunning:
		return Warn, "dnsmasq is not running -- appjail-dns only writes a hosts file, dnsmasq is what answers; jails cannot find each other by name"
	case runsWith(appjail.DNSConf, dnsmasqConf, dnsmasqArgs):
		if !appjailRunning {
			return Warn, "dnsmasq is ready, but appjail-dns is not running -- nothing writes the jail names for it"
		}
		return OK, "running: appjail-dns writes the names, dnsmasq answers them on the AppJail networks only"
	case runsWith(appjail.SetupDNSConf, dnsmasqConf, dnsmasqArgs):
		if !appjailRunning {
			return Warn, "dnsmasq is ready, but appjail-dns is not running -- nothing writes the jail names for it"
		}
		return OK, fmt.Sprintf("running with %s (fjord's bridge-scoped config is optional for split LAN DNS)", appjail.SetupDNSConf)
	case runsWith(appjailDNSMasqConf, dnsmasqConf, dnsmasqArgs):
		return Warn, "dnsmasq answers with appjail's stock config: on every interface, your LAN included, and only through OpenDNS, so jails lose your LAN's names -- Install switches it to fjord's"
	default:
		return Warn, "dnsmasq is running with another config (" + cmp.Or(dnsmasqConf, "its default") + "), so the jail names are not in what it answers; fjord leaves a dnsmasq it did not set up alone"
	}
}

// podmanServiceStaleProbe reports a podman API service older than the podman
// packages it runs on.
//
// Measured on jupiter 2026-09-22: `pkg upgrade` replaced podman, conmon and
// ocijail at 18:28 under a service that had been up since Sep 6. `podman exec`
// on the command line worked -- that is the new binary -- while the identical
// call through the API returned 500 "no such file or directory", so every
// stack's shell was dead and nothing else was. Restarting the service fixed
// it instantly.
//
// Compared by TIME, not by version: that upgrade was almost certainly a port
// revision bump (5.8.6 -> 5.8.6_1), so Client.Version and Server.Version read
// identical and a version check sees nothing wrong.
func podmanServiceStaleProbe(ctx context.Context) (Status, string) {
	pid := strings.TrimSpace(firstLine(run(ctx, "pgrep", "-f", "podman.*system service")))
	if pid == "" {
		return OK, "" // not running: the socket check is the one that says so
	}
	if !podmanInstalled() {
		return OK, "" // podman removed: the podman and socket checks say so, and an install date to compare with is gone
	}
	// etimes is elapsed SECONDS, which needs no date parsing and no locale.
	etimes, err := strconv.Atoi(strings.TrimSpace(firstLine(run(ctx, "ps", "-o", "etimes=", "-p", pid))))
	if err != nil {
		return OK, ""
	}
	started := time.Now().Add(-time.Duration(etimes) * time.Second)

	var newest time.Time
	var newestPkg string
	for _, name := range []string{"podman", "podman6", "netavark", "conmon", "ocijail"} {
		out := strings.TrimSpace(firstLine(run(ctx, "pkg", "query", "%t", name)))
		secs, err := strconv.ParseInt(out, 10, 64)
		if err != nil {
			continue
		}
		if t := time.Unix(secs, 0); t.After(newest) {
			newest, newestPkg = t, name
		}
	}
	if st, detail := serviceStale(started, newest, newestPkg); st != OK {
		return st, detail
	}
	if detail := backendsDiffer(podmanNetBackends(ctx)); detail != "" {
		return Warn, detail
	}
	return OK, "running on the installed version"
}

// podmanNetBackends is the network backend of podman's service and of its
// CLI; tests replace it.
var podmanNetBackends = podman.NetworkBackends

// backendsDiffer says, when podman's service runs with another network
// backend than podman is set to now, what that breaks; "" when they agree or
// one cannot be asked. fjord reads networks from the service and starts
// stacks with the CLI, so the two then work on different sets of networks.
func backendsDiffer(service, cli string) string {
	if service == "" || cli == "" || service == cli {
		return ""
	}
	return fmt.Sprintf("it runs with the %s network backend but podman is now set to %s -- networks and stacks will not match until it is restarted", service, cli)
}

// serviceStale is the comparison on its own, so the rule can be tested without
// a host in the broken state.
func serviceStale(started, installed time.Time, pkg string) (Status, string) {
	if pkg == "" || !installed.After(started) {
		return OK, "running on the installed version"
	}
	return Warn, fmt.Sprintf(
		"running since %s but %s was installed %s -- shells will fail until it is restarted",
		started.Format("2006-01-02 15:04"), pkg, installed.Format("2006-01-02 15:04"))
}

// run is the output of a command, or "" if it fails at all. Every caller here
// treats "cannot tell" as "nothing to report".
func run(ctx context.Context, name string, args ...string) string {
	out, err := execRuns.Output(ctx, name, args...)
	if err != nil {
		return ""
	}
	return string(out)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// stacksDir is where fjord keeps its stacks, for checks that only matter when
// a stack uses something.
func stacksDir(cfg Config) string {
	if d := os.Getenv("FJORD_STACKS_DIR"); d != "" {
		return d
	}
	return filepath.Join(cfg.FjordRoot, "stacks")
}

// directorSpecsMatching names the stacks whose appjail-director.yml matches re.
func directorSpecsMatching(dir string, re *regexp.Regexp) []string {
	var out []string
	specs, _ := filepath.Glob(filepath.Join(dir, "*", "appjail-director.yml"))
	for _, f := range specs {
		if b, err := os.ReadFile(f); err == nil && re.Match(b) {
			out = append(out, filepath.Base(filepath.Dir(f)))
		}
	}
	return out
}

var (
	gitMakejail = regexp.MustCompile(`(?m)^\s*makejail:\s*['"]?(gh|git|gitlab)\+`)
	usesSecret  = regexp.MustCompile(`(?m)^\s*-\s*secret:`)
)

// appjailGitProbe warns only when a stack needs git and it is missing -- a
// host that never builds from GitHub has no reason to install it.
func appjailGitProbe(dir string) func(context.Context) (Status, string) {
	return func(context.Context) (Status, string) {
		if p, err := exec.LookPath("git"); err == nil {
			return OK, p
		}
		if need := directorSpecsMatching(dir, gitMakejail); len(need) > 0 {
			return Warn, strings.Join(need, ", ") + " builds from a makejail on GitHub, and git is not installed"
		}
		return OK, "not installed; only needed for gh+/git+ makejails, and no stack uses one"
	}
}

// appjailSecretsProbe warns only when a stack mounts secrets and rage-keygen
// (rage-encryption) is missing, and says so when the rage that IS installed
// is the video player.
func appjailSecretsProbe(dir string) func(context.Context) (Status, string) {
	return func(context.Context) (Status, string) {
		if p, err := exec.LookPath("rage-keygen"); err == nil {
			return OK, p
		}
		need := directorSpecsMatching(dir, usesSecret)
		if len(need) == 0 {
			return OK, "not installed; only needed for AppJail secrets, and no stack uses them"
		}
		msg := strings.Join(need, ", ") + " uses AppJail secrets, and rage-encryption is not installed"
		if _, err := exec.LookPath("rage"); err == nil {
			msg += " (the rage that is installed is the EFL video player)"
		}
		return Warn, msg
	}
}

// enableService is a check's Fix for an rc service, run for the operator:
// enabled at boot, then (re)started now. The rc script comes with the
// package, so without it the package is what is missing.
func enableService(service, rcvar string) func(context.Context, io.Writer) error {
	return func(ctx context.Context, w io.Writer) error {
		if _, err := os.Stat("/usr/local/etc/rc.d/" + service); err != nil {
			return fmt.Errorf("%s is not installed yet -- install it first", service)
		}
		if err := runShown(ctx, w, nil, "sysrc", rcvar+"=YES"); err != nil {
			return err
		}
		err := runShown(ctx, w, nil, "service", service, "onerestart")
		if err == nil {
			return nil
		}
		// rc gives a service a few seconds to show it is up (podman_service:
		// 5 s for its socket) and calls it failed after that, though it may
		// still be coming up: podman on a new, empty store takes longer. A
		// service that is running soon after is started, not failed.
		if serviceUp(ctx, service, 15*time.Second) {
			fmt.Fprintf(w, "%s took a while, but it is running.\n", service)
			return nil
		}
		return err
	}
}

// serviceUp says whether an rc.d service is running, asked every half
// second for up to wait.
var serviceUp = func(ctx context.Context, service string, wait time.Duration) bool {
	for end := time.Now().Add(wait); ; {
		if out := run(ctx, "service", service, "onestatus"); out != "" && !strings.Contains(out, "not running") {
			return true
		}
		if time.Now().After(end) || ctx.Err() != nil {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// restartService restarts a running rc.d service: the fix for an API
// service older than the binaries under it. Containers are untouched;
// podman is daemonless and the service only answers the socket.
func restartService(service string) func(context.Context, io.Writer) error {
	return func(ctx context.Context, w io.Writer) error {
		// "restart" from a daemon has left podman_service stopped on FreeBSD
		// (jupiter, 2026-10-08; netlab, 2026-10-25): the stop lands, the
		// start does not. So: restart, then make sure it runs, and say so.
		_ = runShown(ctx, w, nil, "service", service, "onerestart")
		for i := 0; i < 10; i++ {
			if run(ctx, "service", service, "onestatus") != "" && !strings.Contains(run(ctx, "service", service, "onestatus"), "not running") {
				return nil
			}
			time.Sleep(500 * time.Millisecond)
		}
		if err := runShown(ctx, w, nil, "service", service, "onestart"); err != nil {
			return err
		}
		if strings.Contains(run(ctx, "service", service, "onestatus"), "not running") {
			return fmt.Errorf("%s did not come back; start it by hand: service %s onestart", service, service)
		}
		return nil
	}
}

// serviceCommands are enableService's commands, for the setup page.
func serviceCommands(service, rcvar string) []string {
	return []string{"sysrc " + rcvar + "=YES", "service " + service + " onerestart"}
}

// setZone installs a zone by name, which skips tzsetup's menu.
func setZone(zone string) func(context.Context, io.Writer) error {
	return func(ctx context.Context, w io.Writer) error {
		return runShown(ctx, w, nil, "tzsetup", zone)
	}
}

// fdescCommands mount fdescfs on /dev/fd now and at every boot.
var fdescCommands = []string{
	"mount -t fdescfs fdesc /dev/fd",
	"echo 'fdesc /dev/fd fdescfs rw 0 0' >> /etc/fstab",
}

// fdescCommandsFor returns the mount commands to show: omits the fstab append
// when fstab already mounts fdescfs on dir.
func fdescCommandsFor(dir, fstab string) []string {
	if b, err := os.ReadFile(fstab); err == nil && fstabMounts(string(b), dir, "fdescfs") {
		return []string{"mount -t fdescfs fdesc " + dir}
	}
	return fdescCommands
}

// fdescProbe asks /dev/fd what conmon asks it: does it list a file this
// process has open? Without fdescfs it lists only 0-2. Looking for fdescfs in
// the mount table is not enough: one mounted elsewhere (/compat/linux/dev/fd)
// does not help.
func fdescProbe(dir string) func(context.Context) (Status, string) {
	return func(context.Context) (Status, string) {
		f, err := os.Open(os.DevNull)
		if err != nil {
			return Unknown, err.Error()
		}
		defer f.Close()
		ents, err := os.ReadDir(dir)
		if err != nil {
			return Unknown, err.Error()
		}
		want := strconv.Itoa(int(f.Fd()))
		for _, e := range ents {
			if e.Name() == want {
				return OK, "fdescfs is mounted on " + dir
			}
		}
		if b, err := os.ReadFile("/etc/fstab"); err == nil && fstabMounts(string(b), dir, "fdescfs") {
			return Warn, dir + " lists only stdin, stdout and stderr: fdescfs is in /etc/fstab but not mounted"
		}
		return Warn, dir + " lists only stdin, stdout and stderr: fdescfs is not mounted there"
	}
}

// mountFdesc mounts fdescfs on dir when it is not already, and adds the
// fstab line when it is missing.
func mountFdesc(dir, fstab string) func(context.Context, io.Writer) error {
	return func(ctx context.Context, w io.Writer) error {
		if st, _ := fdescProbe(dir)(ctx); st != OK {
			if err := runShown(ctx, w, nil, "mount", "-t", "fdescfs", "fdesc", dir); err != nil {
				return err
			}
		}
		return addFdescFstab(w, dir, fstab)
	}
}

// addFdescFstab adds the fstab line mounting fdescfs on dir, once.
func addFdescFstab(w io.Writer, dir, fstab string) error {
	b, err := os.ReadFile(fstab)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if fstabMounts(string(b), dir, "fdescfs") {
		return nil
	}
	line := "fdesc\t" + dir + "\t\tfdescfs\trw\t0\t0\n"
	if len(b) > 0 && b[len(b)-1] != '\n' {
		line = "\n" + line
	}
	fmt.Fprintf(w, "$ echo 'fdesc %s fdescfs rw 0 0' >> %s\n", dir, fstab)
	f, err := os.OpenFile(fstab, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// fstabMounts reports whether fstab has an active line mounting fstype on dir.
func fstabMounts(fstab, dir, fstype string) bool {
	for _, l := range strings.Split(fstab, "\n") {
		f := strings.Fields(l)
		if len(f) >= 3 && !strings.HasPrefix(f[0], "#") && f[1] == dir && f[2] == fstype {
			return true
		}
	}
	return false
}

type kldCheckFunc func(ctx context.Context, file string, mods ...string) (bool, error)
type sysctlReadFunc func(ctx context.Context, key string) (string, error)
type cmdRunnerFunc func(ctx context.Context, w io.Writer, env []string, name string, args ...string) error

var (
	linuxulatorHasKldstat = func() bool {
		_, err := exec.LookPath("kldstat")
		return err == nil
	}
	linuxulatorKldCheck   kldCheckFunc   = kldPresent
	linuxulatorSysctlRead sysctlReadFunc = readSysctl
	linuxulatorRunShown   cmdRunnerFunc  = runShown
)

func linuxulatorCheck() Check {
	return Check{
		ID:       "linuxulator",
		Name:     "Linux binary compatibility (Linuxulator)",
		HostOnly: true,
		Group:    "extras",
		Optional: true,
		Action:   "Enable Linux compatibility",
		Commands: []string{
			"sysrc linux_enable=YES",
			"service linux start",
			"kldload -n linprocfs linsysfs fdescfs tmpfs",
		},
		Probe: linuxulatorProbe,
		Why:   "Runs Linux binaries inside FreeBSD containers using the kernel's Linuxulator syscall layer. Optional: only needed for containers that declare it.",
		Fix:   "sysrc linux_enable=YES\nservice linux start\nkldload -n linprocfs linsysfs fdescfs tmpfs",
		FixFunc: func() string {
			return linuxulatorFix(runtime.GOARCH, linuxulatorHasKldstat(), linuxulatorKldCheck, linuxulatorSysctlRead)
		},
		Install: installLinuxulator,
		Installed: func() bool {
			return linuxulatorInstalledWith(context.Background(), runtime.GOARCH, linuxulatorHasKldstat(), linuxulatorKldCheck, linuxulatorSysctlRead)
		},
	}
}

func linuxulatorInstalledWith(ctx context.Context, arch string, hasKldstat bool, kldCheck kldCheckFunc, sysctlRead sysctlReadFunc) bool {
	if !hasKldstat {
		return false
	}
	miss, err := linuxulatorMissingModules(ctx, arch, kldCheck)
	if err != nil || len(miss) > 0 {
		return false
	}
	inotify, _ := sysctlRead(ctx, "vfs.inotify.max_user_instances")
	return strings.TrimSpace(inotify) != "-1"
}

func linuxulatorProbe(ctx context.Context) (Status, string) {
	return linuxulatorProbeWith(ctx, runtime.GOARCH, linuxulatorHasKldstat(), linuxulatorKldCheck, linuxulatorSysctlRead)
}

func linuxulatorProbeWith(ctx context.Context, arch string, hasKldstat bool, kldCheck kldCheckFunc, sysctlRead sysctlReadFunc) (Status, string) {
	if !hasKldstat {
		return Unknown, "kldstat not available here to check Linuxulator"
	}
	missing, err := linuxulatorMissingModules(ctx, arch, kldCheck)
	if err != nil {
		return Unknown, err.Error()
	}
	inotify, _ := sysctlRead(ctx, "vfs.inotify.max_user_instances")
	return linuxulatorStatus(missing, strings.TrimSpace(inotify))
}

func linuxulatorArchModule(arch string) (string, []string) {
	switch arch {
	case "amd64", "arm64":
		return "linux64", []string{"linux64elf"}
	default:
		return "", nil
	}
}

func linuxulatorMissingModules(ctx context.Context, arch string, kldCheck kldCheckFunc) ([]string, error) {
	type modSpec struct {
		file string
		mods []string
	}
	var specs []modSpec
	if archFile, archMods := linuxulatorArchModule(arch); archFile != "" {
		specs = append(specs, modSpec{file: archFile, mods: archMods})
	}
	for _, m := range []string{"linprocfs", "linsysfs", "fdescfs", "tmpfs"} {
		specs = append(specs, modSpec{file: m, mods: []string{m}})
	}
	var missing []string
	for _, sp := range specs {
		loaded, err := kldCheck(ctx, sp.file, sp.mods...)
		if err != nil {
			return nil, err
		}
		if !loaded {
			missing = append(missing, sp.file)
		}
	}
	return missing, nil
}

func linuxulatorStatus(missing []string, inotify string) (Status, string) {
	if len(missing) > 0 && inotify == "-1" {
		return Warn, fmt.Sprintf("missing kernel modules: %s; vfs.inotify.max_user_instances is -1 (disables inotify inside containers)", strings.Join(missing, ", "))
	}
	if len(missing) > 0 {
		return Warn, fmt.Sprintf("missing kernel modules: %s -- Linux compatibility is not enabled", strings.Join(missing, ", "))
	}
	if inotify == "-1" {
		return Warn, "kernel modules loaded, but vfs.inotify.max_user_instances is -1 -- inotify_init() fails with EMFILE inside containers"
	}
	return OK, "Linuxulator kernel modules loaded"
}

func linuxulatorFix(arch string, hasKldstat bool, kldCheck kldCheckFunc, sysctlRead sysctlReadFunc) string {
	const fallback = "sysrc linux_enable=YES\nservice linux start\nkldload -n linprocfs linsysfs fdescfs tmpfs"
	if !hasKldstat {
		return fallback
	}
	ctx := context.Background()
	miss, err := linuxulatorMissingModules(ctx, arch, kldCheck)
	inotify, _ := sysctlRead(ctx, "vfs.inotify.max_user_instances")
	var lines []string
	if err != nil {
		lines = append(lines, "sysrc linux_enable=YES", "service linux start", "kldload -n linprocfs linsysfs fdescfs tmpfs")
	} else if len(miss) > 0 {
		lines = append(lines, "sysrc linux_enable=YES", "service linux start")
		var fsMiss []string
		for _, m := range miss {
			if m == "linprocfs" || m == "linsysfs" || m == "fdescfs" || m == "tmpfs" {
				fsMiss = append(fsMiss, m)
			}
		}
		if len(fsMiss) > 0 {
			lines = append(lines,
				"kldload -n "+strings.Join(fsMiss, " "),
				"# persist across reboots (or add matching entries in /etc/fstab):",
				`sysrc kld_list+="`+strings.Join(fsMiss, " ")+`"`,
			)
		}
	}
	if strings.TrimSpace(inotify) == "-1" {
		lines = append(lines,
			"sysctl vfs.inotify.max_user_instances=256",
			"echo 'vfs.inotify.max_user_instances=256' >> "+sysctlConf,
		)
	}
	if len(lines) == 0 {
		return "sysrc linux_enable=YES\nservice linux start"
	}
	return strings.Join(lines, "\n")
}

func installLinuxulator(ctx context.Context, w io.Writer) error {
	return installLinuxulatorWith(ctx, w, linuxulatorKldCheck, linuxulatorSysctlRead, linuxulatorRunShown, sysctlConf)
}

func installLinuxulatorWith(ctx context.Context, w io.Writer, kldCheck kldCheckFunc, sysctlRead sysctlReadFunc, runCmd cmdRunnerFunc, sysctlPath string) error {
	if err := runCmd(ctx, w, nil, "sysrc", "linux_enable=YES"); err != nil {
		return err
	}
	if err := runCmd(ctx, w, nil, "service", "linux", "start"); err != nil {
		return err
	}
	var fsLoaded []string
	for _, mod := range []string{"linprocfs", "linsysfs", "fdescfs", "tmpfs"} {
		loaded, err := kldCheck(ctx, mod, mod)
		if err != nil {
			return err
		}
		if !loaded {
			if err := runCmd(ctx, w, nil, "kldload", mod); err != nil {
				return err
			}
			fsLoaded = append(fsLoaded, mod)
		}
	}
	if len(fsLoaded) > 0 {
		if err := runCmd(ctx, w, nil, "sysrc", "kld_list+="+strings.Join(fsLoaded, " ")); err != nil {
			return err
		}
	}
	if inotify, _ := sysctlRead(ctx, "vfs.inotify.max_user_instances"); strings.TrimSpace(inotify) == "-1" {
		if err := runCmd(ctx, w, nil, "sysctl", "vfs.inotify.max_user_instances=256"); err != nil {
			return err
		}
		if err := keepSysctl(w, sysctlPath, "vfs.inotify.max_user_instances", "256"); err != nil {
			return err
		}
	}
	return nil
}

func kldPresent(ctx context.Context, file string, mods ...string) (bool, error) {
	if err := exec.CommandContext(ctx, "kldstat", "-q", "-n", file).Run(); ctx.Err() != nil {
		return false, fmt.Errorf("could not check %s in time", file)
	} else if err == nil {
		return true, nil
	}
	for _, m := range mods {
		if err := exec.CommandContext(ctx, "kldstat", "-q", "-m", m).Run(); ctx.Err() != nil {
			return false, fmt.Errorf("could not check %s in time", file)
		} else if err == nil {
			return true, nil
		}
	}
	return false, nil
}

func readSysctl(ctx context.Context, key string) (string, error) {
	out, err := execRuns.Output(ctx, "sysctl", "-n", key)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
