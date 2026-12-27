package doctor

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/engine/appjail"
)

// The real numbers from jupiter, 2026-09-22. podman_service had been up since
// Sep 6; `pkg upgrade` replaced podman under it on Sep 21. Every stack's shell
// returned 500 "no such file or directory" from the API while `podman exec` on
// the command line worked, so it read as a fjord bug rather than a host one.
func TestServiceStaleCatchesTheJupiterIncident(t *testing.T) {
	started := time.Date(2026, 9, 6, 0, 23, 12, 0, time.Local)
	installed := time.Date(2026, 9, 21, 18, 28, 0, 0, time.Local)

	st, msg := serviceStale(started, installed, "podman")
	if st != Warn {
		t.Fatalf("status = %v, want Warn: a service older than its package is the whole bug", st)
	}
	for _, want := range []string{"2026-09-06", "podman", "2026-09-21", "restarted"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message should mention %q, got %q", want, msg)
		}
	}
}

// Restarted after the upgrade, which is the state every healthy host is in.
func TestServiceStaleQuietWhenCurrent(t *testing.T) {
	installed := time.Date(2026, 9, 21, 18, 28, 0, 0, time.Local)
	started := installed.Add(2 * time.Hour)
	if st, _ := serviceStale(started, installed, "podman"); st != OK {
		t.Errorf("status = %v, want OK", st)
	}
	// Nothing to compare against is not a problem either.
	if st, _ := serviceStale(started, time.Time{}, ""); st != OK {
		t.Errorf("status = %v with no package time, want OK", st)
	}
}

// versionBelow compares every part it is given, not just major.minor.
func TestVersionBelowComparesEveryPartAskedFor(t *testing.T) {
	for _, c := range []struct {
		v    string
		want []int
		old  bool
	}{
		{"0.6.0", []int{0, 6, 1}, true},
		{"0.6.1", []int{0, 6, 1}, false},
		{"0.6.2", []int{0, 6, 1}, false},
		{"0.7", []int{0, 6, 1}, false},
		{"0.6", []int{0, 6, 1}, true}, // a missing part counts as 0
		{"0.5.9", []int{0, 6, 1}, true},
		{"5.4.2", []int{5, 5}, true},
		{"5.5.0", []int{5, 5}, false},
		{"5.7.0", []int{5, 5}, false},
		{"", []int{5, 5}, false}, // unknown: no warning
	} {
		if got := versionBelow(c.v, c.want...); got != c.old {
			t.Errorf("versionBelow(%q, %v) = %v, want %v", c.v, c.want, got, c.old)
		}
	}
}

// A host with no /etc/localtime (FreeBSD's VM images) cannot start an AppJail
// jail; the check must say so, and name the zone once there is one.
func TestLocaltimeProbe(t *testing.T) {
	dir := t.TempDir()
	lt := filepath.Join(dir, "localtime")
	if st, _ := localtimeProbe(lt)(context.Background()); st != Fail {
		t.Fatalf("missing localtime: %s, want fail", st)
	}
	zone := filepath.Join(dir, "UTC")
	os.WriteFile(zone, []byte("TZif"), 0o644)
	os.Symlink(zone, lt)
	if st, d := localtimeProbe(lt)(context.Background()); st != OK || d != zone {
		t.Fatalf("symlinked zone: %s %q", st, d)
	}
	os.Remove(zone) // dangling link: still no timezone
	if st, _ := localtimeProbe(lt)(context.Background()); st != Fail {
		t.Fatalf("dangling localtime: %s, want fail", st)
	}
}

// The timezone check sets the browser's zone only when it is a plain name
// this host has; anything else falls back to UTC rather than reaching tzsetup.
func TestHostZone(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "America"), 0o755)
	os.WriteFile(filepath.Join(dir, "America", "New_York"), []byte("TZif"), 0o644)
	os.WriteFile(filepath.Join(dir, "UTC"), []byte("TZif"), 0o644)
	for _, c := range []struct{ want, got string }{
		{"America/New_York", "America/New_York"},
		{"", "UTC"},
		{"Mars/Olympus_Mons", "UTC"}, // not on this host
		{"America", "UTC"},           // a directory, not a zone
		{"-n", "UTC"},                // an option
		{"../../etc/passwd", "UTC"},
		{"/etc/passwd", "UTC"},
	} {
		if got := hostZone(dir, c.want); got != c.got {
			t.Errorf("hostZone(%q) = %q, want %q", c.want, got, c.got)
		}
	}
}

// appjail-dns is only "running" when dnsmasq answers with appjail's config;
// each missing piece is named, in the order it gets fixed.
func TestAppjailDNSStatus(t *testing.T) {
	conf, stock, setupConf := appjail.DNSConf, appjailDNSMasqConf, appjail.SetupDNSConf
	cases := []struct {
		name                                        string
		installed, dnsmasqInstalled, dnsmasqRunning bool
		dnsmasqConf, dnsmasqArgs                    string
		appjailRunning                              bool
		resolved                                    string
		want                                        Status
		saying                                      string
	}{
		{"nothing installed", false, false, false, "", "", false, "", Warn, "appjail-dns is not installed"},
		{"no dnsmasq", true, false, false, "", "", true, "", Warn, "dnsmasq is not installed"},
		{"dnsmasq stopped", true, true, false, "", "", true, "", Warn, "dnsmasq is not running"},
		{"dnsmasq on its own config", true, true, true, "/usr/local/etc/dnsmasq.conf", "123 dnsmasq -C /usr/local/etc/dnsmasq.conf", true, "", Warn, "fjord leaves a dnsmasq it did not set up alone"},
		{"dnsmasq on its default file", true, true, true, "", "123 dnsmasq", true, "", Warn, "its default"},
		{"appjail's stock config without live resolution", true, true, true, stock, "", true, "", Warn, "every interface, your LAN included"},
		{"dnsmasq right, appjail-dns stopped", true, true, true, conf, "", false, "", Warn, "appjail-dns is not running"},
		{"all there, by rc var", true, true, true, conf, "", true, "", OK, "AppJail networks only"},
		{"all there, config on the command line", true, true, true, "", "123 dnsmasq -C " + conf, true, "", OK, "running"},
		{"AppJail.setup config running", true, true, true, setupConf, "", true, "", OK, setupConf},
		{"AppJail.setup config on command line", true, true, true, "", "123 dnsmasq -C " + setupConf, true, "", OK, "split LAN DNS"},
		{"AppJail.setup config with appjail-dns stopped", true, true, true, setupConf, "", false, "", Warn, "appjail-dns is not running"},
		{"live resolution with custom dnsmasq", true, true, true, "/usr/local/etc/dnsmasq.conf", "", true, "ajnet.appjail", OK, "ajnet.appjail resolves"},
		{"live resolution without dnsmasq binary (other resolver)", true, false, false, "", "", true, "ajnet.appjail", OK, "ajnet.appjail resolves"},
		{"live resolution ignored when appjail-dns stopped", true, true, true, conf, "", false, "ajnet.appjail", Warn, "appjail-dns is not running"},
	}
	for _, c := range cases {
		got, msg := appjailDNSStatus(c.installed, c.dnsmasqInstalled, c.dnsmasqRunning, c.dnsmasqConf, c.dnsmasqArgs, c.appjailRunning, c.resolved)
		if got != c.want || !strings.Contains(msg, c.saying) {
			t.Errorf("%s: %v %q, want %v saying %q", c.name, got, msg, c.want, c.saying)
		}
	}
}

// netlab-legacy took LAN leases on its containers' epairs: FreeBSD's VM image
// sets ifconfig_DEFAULT="DHCP", and devd runs dhclient on each new interface.
func TestDefaultDHCPStatus(t *testing.T) {
	cases := []struct {
		value, nic string
		want       Status
		saying     string
	}{
		{"DHCP", "vtnet0", Warn, `sysrc ifconfig_vtnet0="DHCP"; sysrc -x ifconfig_DEFAULT`},
		{"SYNCDHCP accept_rtadv", "em0", Warn, `ifconfig_em0="SYNCDHCP accept_rtadv"`},
		{"DHCP", "", Warn, "every container interface"},
		{"", "vtnet0", OK, "does not use DHCP"},
		{"inet 192.168.1.5/24", "vtnet0", OK, "does not use DHCP"},
	}
	for _, c := range cases {
		got, msg := defaultDHCPStatus(c.value, c.nic)
		if got != c.want || !strings.Contains(msg, c.saying) {
			t.Errorf("%q on %q: %v %q, want %v saying %q", c.value, c.nic, got, msg, c.want, c.saying)
		}
	}
}

// A plugin from before cni-epair v1.1.3 answers FEATURES exactly like a fixed
// one, but its dhclient sends the host's hostname for every container lease.
func TestEpairProbeWarnsOnPluginThatSendsTheHostName(t *testing.T) {
	dir := t.TempDir()
	plugin := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := plugin("old", "echo dhcp\n# interface \"$iface\" { script \"$dir/script\"; }\n")
	fixed := plugin("fixed", "echo dhcp\n# interface \"$iface\" { send host-name \"$(dhcp_hostname)\"; }\n")
	nodhcp := plugin("nodhcp", "true\n")
	for _, c := range []struct {
		path string
		want Status
		says string
	}{
		{old, Warn, "update it to " + epairVersion},
		{fixed, OK, "with DHCP support"},
		{nodhcp, OK, "no DHCP support"},
		{filepath.Join(dir, "missing"), Warn, "not installed"},
	} {
		st, msg := epairProbeAt(context.Background(), c.path)
		if st != c.want || !strings.Contains(msg, c.says) {
			t.Errorf("%s: (%v, %q), want %v saying %q", filepath.Base(c.path), st, msg, c.want, c.says)
		}
	}
}

// A service that kept the backend it started with is reported; one that
// cannot be asked is not.
func TestBackendsDiffer(t *testing.T) {
	if got := backendsDiffer("cni", "netavark"); !strings.Contains(got, "cni network backend") || !strings.Contains(got, "set to netavark") {
		t.Errorf("got %q", got)
	}
	for _, c := range [][2]string{{"netavark", "netavark"}, {"", "netavark"}, {"cni", ""}} {
		if got := backendsDiffer(c[0], c[1]); got != "" {
			t.Errorf("%v: got %q", c, got)
		}
	}
}

// AppJail's pf check can be fixed with a click, like podman's: its lines go
// in with the translation rules, ahead of the host's own filter rules, next
// to netavark's, and a second run adds nothing.
func TestAppjailPfFixable(t *testing.T) {
	c := appjailPfCheck()
	if c.Install == nil || c.Action == "" {
		t.Fatal("no one-click fix")
	}
	cmds := strings.Join(c.Commands, "\n")
	if !strings.Contains(cmds, `nat-anchor "appjail-nat/jail/*"`) || !strings.Contains(cmds, "pfctl -nf") {
		t.Errorf("commands:\n%s", cmds)
	}
	conf := "nat-anchor \"netavark/*\"\nrdr-anchor \"netavark/*\"\nanchor \"netavark/*\"\npass all\n"
	got, added := pfInsert(conf, appjailPfRules())
	if len(added) != 3 {
		t.Fatalf("added %v", added)
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	idx := func(l string) int { return slices.Index(lines, l) }
	for _, r := range appjailPfRules() {
		if i := idx(r); i < 0 || i > idx(`anchor "netavark/*"`) || i > idx("pass all") {
			t.Errorf("%s at %d:\n%s", r, i, got)
		}
	}
	if _, again := pfInsert(got, appjailPfRules()); len(again) != 0 {
		t.Errorf("second run added %v", again)
	}
}

func TestAppjailPfPlannedBeforeAppjailInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	hasCheck := func(engines ...string) bool {
		rep := Run(context.Background(), Config{Engines: engines, FjordRoot: t.TempDir()})
		return slices.ContainsFunc(rep.Checks, func(r Result) bool { return r.ID == "appjail-pf" })
	}
	if hasCheck("podman") {
		t.Fatal("appjail-pf appeared on a podman-only check run")
	}
	if !hasCheck("podman", "appjail") {
		t.Fatal("appjail-pf omitted when appjail was selected before installation")
	}
}

func TestLinuxulatorCheckMetadata(t *testing.T) {
	c := linuxulatorCheck()
	if c.ID != "linuxulator" || !c.Optional || !c.HostOnly || c.Engine != "" {
		t.Fatalf("unexpected linuxulator metadata: %+v", c)
	}
	if c.Install == nil || c.Action == "" {
		t.Fatal("linuxulator must provide a one-click Install hook")
	}
}

func TestLinuxulatorProbe(t *testing.T) {
	allLoaded := func(loaded ...string) kldCheckFunc {
		set := map[string]bool{}
		for _, m := range loaded {
			set[m] = true
		}
		return func(_ context.Context, file string, mods ...string) (bool, error) {
			if set[file] {
				return true, nil
			}
			for _, m := range mods {
				if set[m] {
					return true, nil
				}
			}
			return false, nil
		}
	}
	sysctlVal := func(v string) sysctlReadFunc {
		return func(context.Context, string) (string, error) { return v, nil }
	}

	if st, _ := linuxulatorProbeWith(context.Background(), "amd64", false, allLoaded(), sysctlVal("256")); st != Unknown {
		t.Fatalf("missing kldstat: got %v, want Unknown", st)
	}

	if st, msg := linuxulatorProbeWith(context.Background(), "amd64", true, allLoaded("linux64", "linprocfs", "linsysfs", "fdescfs", "tmpfs"), sysctlVal("256")); st != OK {
		t.Fatalf("all loaded on amd64: got %v (%q), want OK", st, msg)
	}

	if st, msg := linuxulatorProbeWith(context.Background(), "arm64", true, allLoaded("linprocfs", "linsysfs", "fdescfs", "tmpfs"), sysctlVal("256")); st != Warn || !strings.Contains(msg, "linux64") {
		t.Fatalf("missing linux64 on arm64: got %v (%q)", st, msg)
	}

	if st, msg := linuxulatorProbeWith(context.Background(), "arm64", true, allLoaded("linux64", "linprocfs", "linsysfs", "fdescfs", "tmpfs"), sysctlVal("256")); st != OK {
		t.Fatalf("all loaded on arm64: got %v (%q), want OK", st, msg)
	}

	if st, msg := linuxulatorProbeWith(context.Background(), "amd64", true, allLoaded("linux64", "fdescfs"), sysctlVal("256")); st != Warn || !strings.Contains(msg, "linprocfs") || !strings.Contains(msg, "linsysfs") || !strings.Contains(msg, "tmpfs") {
		t.Fatalf("missing fs modules: got %v (%q)", st, msg)
	}

	if st, msg := linuxulatorProbeWith(context.Background(), "amd64", true, allLoaded("linux64", "linprocfs", "linsysfs", "fdescfs", "tmpfs"), sysctlVal("-1")); st != Warn || !strings.Contains(msg, "vfs.inotify.max_user_instances") {
		t.Fatalf("inotify -1: got %v (%q)", st, msg)
	}

	if linuxulatorInstalledWith(context.Background(), "amd64", true, allLoaded("linux64", "linprocfs", "linsysfs", "fdescfs", "tmpfs"), sysctlVal("-1")) {
		t.Fatal("linuxulatorInstalledWith = true with inotify=-1, want false so Installable stays true")
	}
	if !linuxulatorInstalledWith(context.Background(), "arm64", true, allLoaded("linux64", "linprocfs", "linsysfs", "fdescfs", "tmpfs"), sysctlVal("256")) {
		t.Fatal("linuxulatorInstalledWith = false on healthy arm64 host, want true")
	}
}

func TestLinuxulatorInstallAndFix(t *testing.T) {
	var cmds []string
	runRec := func(_ context.Context, _ io.Writer, _ []string, name string, args ...string) error {
		cmds = append(cmds, strings.Join(append([]string{name}, args...), " "))
		return nil
	}
	kldAfterStart := func(_ context.Context, file string, _ ...string) (bool, error) {
		// Simulate service linux start loading linprocfs and fdescfs, leaving linsysfs and tmpfs unloaded.
		return file == "linprocfs" || file == "fdescfs", nil
	}
	sysctlPath := filepath.Join(t.TempDir(), "sysctl.conf")
	if err := installLinuxulatorWith(context.Background(), io.Discard, kldAfterStart, func(context.Context, string) (string, error) { return "-1", nil }, runRec, sysctlPath); err != nil {
		t.Fatalf("installLinuxulatorWith: %v", err)
	}
	want := []string{
		"sysrc linux_enable=YES",
		"service linux start",
		"kldload linsysfs",
		"kldload tmpfs",
		"sysrc kld_list+=linsysfs tmpfs",
		"sysctl vfs.inotify.max_user_instances=256",
	}
	if !slices.Equal(cmds, want) {
		t.Fatalf("ran commands %v, want %v", cmds, want)
	}
	confBytes, err := os.ReadFile(sysctlPath)
	if err != nil || !strings.Contains(string(confBytes), "vfs.inotify.max_user_instances=256") {
		t.Fatalf("sysctl.conf = (%q, %v), want vfs.inotify.max_user_instances=256", string(confBytes), err)
	}

	fix := linuxulatorFix("amd64", true, func(_ context.Context, file string, _ ...string) (bool, error) {
		return file != "tmpfs", nil
	}, func(context.Context, string) (string, error) { return "-1", nil })
	for _, sub := range []string{
		"sysrc linux_enable=YES",
		"service linux start",
		"kldload -n tmpfs",
		`sysrc kld_list+="tmpfs"`,
		"/etc/fstab",
		"sysctl vfs.inotify.max_user_instances=256",
		"echo 'vfs.inotify.max_user_instances=256' >> " + sysctlConf,
	} {
		if !strings.Contains(fix, sub) {
			t.Errorf("fix missing %q:\n%s", sub, fix)
		}
	}
}

func TestRunOneFdescfsSpawnsZeroZFS(t *testing.T) {
	oldHas := appDataHasZFS
	oldPlan := appDataPlanLoc
	oldPool := appDataFirstPool
	t.Cleanup(func() {
		appDataHasZFS = oldHas
		appDataPlanLoc = oldPlan
		appDataFirstPool = oldPool
	})
	zfsCalls := 0
	appDataHasZFS = func(context.Context) bool { zfsCalls++; return true }
	appDataPlanLoc = func(context.Context, string) dataset.LocationPlan { zfsCalls++; return dataset.LocationPlan{} }
	appDataFirstPool = func(context.Context) string { zfsCalls++; return "zroot" }

	if _, ok := RunOne(context.Background(), Config{Engines: []string{"podman"}, AppData: "/containers"}, "fdescfs"); !ok {
		t.Fatal("expected fdescfs check on FreeBSD")
	}
	if zfsCalls != 0 {
		t.Fatalf("RunOne(fdescfs) invoked ZFS hooks %d times, want 0", zfsCalls)
	}
}
