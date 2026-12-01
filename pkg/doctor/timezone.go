package doctor

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/daemonless/fjord/pkg/timezone"
)

var zoneName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)

// hostZone is the zone the timezone check sets: the one asked for when this
// host has it, else UTC. Only plain zone names pass, so nothing reaches
// tzsetup or timedatectl as an option or a path outside zoneinfo.
func hostZone(zoneinfo, want string) string {
	if zoneName.MatchString(want) {
		if fi, err := os.Stat(filepath.Join(zoneinfo, want)); err == nil && fi.Mode().IsRegular() {
			return want
		}
	}
	return "UTC"
}

// localtimeProbe: a dangling localtime symlink counts as none (os.Stat follows it).
func localtimeProbe(path string) func(context.Context) (Status, string) {
	return func(context.Context) (Status, string) {
		if _, err := os.Stat(path); err != nil {
			return Fail, "no timezone is set on this host; containers and scheduled tasks will fall back to UTC"
		}
		if dst, err := os.Readlink(path); err == nil {
			if _, after, ok := strings.Cut(dst, "/zoneinfo/"); ok && after != "" {
				return OK, after
			}
			return OK, strings.TrimPrefix(dst, "/usr/share/zoneinfo/")
		}
		if path == "/etc/localtime" {
			if tz := timezone.DetectHost(); tz != "" {
				return OK, tz
			}
		}
		return OK, "set"
	}
}
