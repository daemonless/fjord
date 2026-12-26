package main

import (
	"slices"
	"testing"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
)

// An engine for another OS is not offered at all: on Linux AppJail came up
// in Settings with an Install button for a FreeBSD package, and as a
// checkbox on the first Setup screen.
func TestEnginesForOS(t *testing.T) {
	all := []engine.Descriptor{{Name: "podman"}, {Name: "appjail", OS: "freebsd"}}
	names := func(ds []engine.Descriptor) (out []string) {
		for _, d := range ds {
			out = append(out, d.Name)
		}
		return out
	}
	if got := names(enginesFor(all, "linux")); len(got) != 1 || got[0] != "podman" {
		t.Errorf("linux: %v", got)
	}
	if got := names(enginesFor(all, "freebsd")); len(got) != 2 {
		t.Errorf("freebsd: %v", got)
	}
}

func TestEngineInstallSetupStepsIncludesPluginsAndOrdersServicesLast(t *testing.T) {
	checks := []doctor.Result{
		{ID: "podman", Engine: "podman", Status: doctor.OK, Installable: true},
		{ID: "socket", Engine: "podman", Status: doctor.Fail, Installable: true, Commands: []string{"sysrc podman_service_enable=YES", "service podman_service onerestart"}},
		{ID: "fdescfs", Engine: "podman", Status: doctor.Fail, Installable: true, Commands: []string{"mount -t fdescfs fdesc /dev/fd"}},
		{ID: "epair", Engine: "podman", Group: "networking", Optional: true, Status: doctor.Warn, Installable: true, Commands: []string{"fetch -o /usr/local/libexec/cni/epair https://example.invalid/epair"}},
		{ID: "pf", Engine: "podman", Group: "firewall", Status: doctor.Warn, Installable: true, Commands: []string{"pfctl -f /etc/pf.conf"}},
		{ID: "linuxulator", Group: "extras", Optional: true, Status: doctor.Warn, Installable: true, Commands: []string{"sysrc linux_enable=YES"}},
		{ID: "appjail-pf", Engine: "appjail", Status: doctor.Warn, Installable: true},
	}
	got := engineInstallSetupSteps(checks, "podman")
	want := []string{"fdescfs", "epair", "pf", "socket"}
	if !slices.Equal(got, want) {
		t.Fatalf("engineInstallSetupSteps = %v, want %v", got, want)
	}
}
