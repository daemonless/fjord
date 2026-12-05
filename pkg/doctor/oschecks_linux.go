package doctor

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// osChecks are the Linux host's own: timezone and its firewall, which on
// Fedora Server (firewalld) blocked fjord's page from the LAN with nothing
// saying why.
func osChecks(cfg Config) []Check {
	port := listenPort()
	zone := hostZone("/usr/share/zoneinfo", cfg.TimeZone)
	tzCmd := "ln -sf /usr/share/zoneinfo/" + zone + " /etc/localtime"
	if _, err := exec.LookPath("timedatectl"); err == nil {
		tzCmd = "timedatectl set-timezone " + zone
	}
	checks := []Check{{
		ID: "timezone", Name: "host timezone", HostOnly: true,
		Probe:    localtimeProbe("/etc/localtime"),
		Commands: []string{tzCmd},
		Action:   "Set the timezone to " + zone,
		Why:      "Containers and scheduled tasks inherit the host timezone. Without /etc/localtime set, stacks and schedules fall back to UTC.",
		Fix:      tzCmd,
	}, {
		ID: "dhcp-proxy", Name: "DHCP for LAN networks", Group: "networking", HostOnly: true, Optional: true,
		Probe: func(ctx context.Context) (Status, string) {
			out, _ := exec.CommandContext(ctx, "systemctl", "is-active", "netavark-dhcp-proxy.socket").Output()
			if strings.TrimSpace(string(out)) == "active" {
				return OK, "netavark-dhcp-proxy.socket is active"
			}
			return Warn, "netavark-dhcp-proxy.socket is not active: LAN networks can only use a pool of addresses"
		},
		Why: "A LAN network whose addresses come from your DHCP server asks it through netavark's dhcp-proxy. Without it, LAN networks take addresses from a pool this host hands out.",
		Fix: "systemctl enable --now netavark-dhcp-proxy.socket",
	}, {
		ID: "firewall", Name: "host firewall", Group: "firewall", HostOnly: true, Optional: true,
		Probe: func(ctx context.Context) (Status, string) {
			if out, err := exec.CommandContext(ctx, "firewall-cmd", "--state").Output(); err == nil && strings.TrimSpace(string(out)) == "running" {
				q := exec.CommandContext(ctx, "firewall-cmd", "--query-port="+port+"/tcp").Run()
				return firewallVerdict("firewalld", q == nil, port)
			}
			if out, err := exec.CommandContext(ctx, "ufw", "status").Output(); err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Status: active") {
				return firewallVerdict("ufw", ufwAllows(string(out), port), port)
			}
			return firewallVerdict("", false, port)
		},
		Why: "fjord's page is on port " + port + ". A host firewall that does not let it in leaves the page reachable only from this machine.",
		Fix: "# firewalld (Fedora, RHEL):\nfirewall-cmd --permanent --add-port=" + port + "/tcp\nfirewall-cmd --reload\n# ufw (Debian, Ubuntu):\nufw allow " + port + "/tcp",
	}}
	if enf, err := os.ReadFile("/sys/fs/selinux/enforce"); err == nil && strings.TrimSpace(string(enf)) == "1" {
		if _, err := exec.LookPath("getsebool"); err == nil {
			checks = append(checks, Check{
				ID: "selinux-smb", Name: "SMB shares in containers (SELinux)", Group: "extras", HostOnly: true, Optional: true,
				Action:   "Allow containers to read SMB shares",
				Commands: []string{"setsebool -P virt_use_samba 1"},
				Probe: func(ctx context.Context) (Status, string) {
					out, err := exec.CommandContext(ctx, "getsebool", "virt_use_samba").Output()
					if err == nil && strings.HasSuffix(strings.TrimSpace(string(out)), "on") {
						return OK, "virt_use_samba is on"
					}
					return Warn, "virt_use_samba is off: SELinux blocks containers from reading SMB mounts"
				},
				Install: func(ctx context.Context, w io.Writer) error {
					fmt.Fprintln(w, "$ setsebool -P virt_use_samba 1")
					cmd := exec.CommandContext(ctx, "setsebool", "-P", "virt_use_samba", "1")
					cmd.Stdout = w
					cmd.Stderr = w
					return cmd.Run()
				},
				Why: "On SELinux hosts, containers are denied access to mounted SMB/CIFS shares unless the virt_use_samba policy boolean is enabled.",
				Fix: "setsebool -P virt_use_samba 1",
			})
		}
	}
	return checks
}
