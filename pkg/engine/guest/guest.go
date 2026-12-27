// Package guest provides the embedded POSIX /bin/sh helper executed inside
// persistent jails and containers for package management, service discovery,
// container-safe package quirks, and clean PID 1 signal handling.
package guest

import (
	_ "embed"
	"sort"
	"strings"

	"github.com/daemonless/fjord/pkg/engine"
)

// Script is the embedded POSIX /bin/sh guest helper fed on stdin to
// `/bin/sh -s -- <subcommand> [args...]`.
//
//go:embed guest.sh
var Script string

// KeepAliveLoop runs as PID 1 for bare OS base images that ship without an
// init daemon. It first performs a container-safe boot pass to start enabled
// services, then sleeps in the background and waits in `/bin/sh` so PID 1
// handles SIGTERM/SIGINT immediately (<10ms instead of Podman's 10s SIGKILL
// timeout) and reaps reparented child processes on wakeup.
const KeepAliveLoop = `_bg=""; ` +
	`if [ -x /sbin/rcd ]; then /sbin/rcd >/dev/null 2>&1 </dev/null & _bg=$!; ` +
	`elif [ -f /etc/rc.subr ] && [ -r /etc/rc ]; then /bin/sh /etc/rc >/dev/null 2>&1 </dev/null || :; ` +
	`elif command -v openrc >/dev/null 2>&1; then mkdir -p /run/openrc && touch /run/openrc/softlevel && openrc default >/dev/null 2>&1 </dev/null || :; ` +
	`elif command -v runsvdir >/dev/null 2>&1 && [ -d /var/service ]; then runsvdir -P /var/service >/dev/null 2>&1 </dev/null & _bg=$!; ` +
	`elif [ -d /etc/rc2.d ]; then for _s in /etc/rc2.d/S*; do [ -x "$_s" ] && "$_s" start >/dev/null 2>&1 </dev/null || :; done; ` +
	`fi; ` +
	`trap 'kill $! $_bg 2>/dev/null || :; wait 2>/dev/null || :; exit 0' TERM INT HUP; ` +
	`while :; do sleep 86400 & wait $! || :; done`

// ExecArgs builds the `/bin/sh -s -- <subcmd> [args...]` invocation paired with
// Script on stdin.
func ExecArgs(subcmd string, args ...string) []string {
	out := make([]string, 0, 4+len(args))
	out = append(out, "/bin/sh", "-s", "--", subcmd)
	out = append(out, args...)
	return out
}

// ParsePackages parses `guest.sh pkg-list` lines ("<name> <version>") into a
// sorted JailPackage slice.
func ParsePackages(raw string) []engine.JailPackage {
	var pkgs []engine.JailPackage
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		ver := ""
		if len(f) >= 2 {
			ver = f[1]
		}
		pkgs = append(pkgs, engine.JailPackage{Name: f[0], Version: ver})
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].Name < pkgs[j].Name })
	return pkgs
}

// ParseServices parses `guest.sh svc-list` lines into a sorted JailService slice.
func ParseServices(raw string) []engine.JailService {
	byName := map[string]engine.JailService{}
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		switch f[0] {
		case "rcd":
			if len(f) >= 4 {
				if _, exists := byName[f[1]]; !exists {
					byName[f[1]] = engine.JailService{
						Name:    f[1],
						Running: f[2] == "running",
						Enabled: strings.EqualFold(f[3], "YES"),
					}
				}
			}
		case "rcctl":
			st := strings.ToLower(f[2])
			byName[f[1]] = engine.JailService{
				Name:    f[1],
				Running: st == "running" || st == "started",
				Enabled: st != "disabled" && st != "nostart",
			}
		}
	}
	res := make([]engine.JailService, 0, len(byName))
	for _, s := range byName {
		res = append(res, s)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Name < res[j].Name })
	return res
}
