// Package timezone resolves host and configured IANA timezones for fjord.
package timezone

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var zoneNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)

// Valid reports whether zone is a usable IANA timezone name present in the
// system timezone database.
func Valid(zone string) bool {
	if zone == "" || zone == "Local" || !zoneNameRe.MatchString(zone) {
		return false
	}
	_, err := time.LoadLocation(zone)
	return err == nil
}

// DetectHost returns the host's configured IANA timezone name, or "" if none
// can be determined.
func DetectHost() string {
	return detectHost("")
}

func detectHost(root string) string {
	for _, rel := range []string{"/var/db/zoneinfo", "/etc/timezone"} {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		line := strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0])
		if Valid(line) {
			return line
		}
	}
	if link, err := os.Readlink(filepath.Join(root, "/etc/localtime")); err == nil {
		if _, after, ok := strings.Cut(link, "/zoneinfo/"); ok {
			after = strings.TrimSpace(after)
			if Valid(after) {
				return after
			}
		}
	}
	return ""
}

// Effective chooses the active IANA timezone: configured override, then host
// timezone, falling back to "UTC".
func Effective(configured, host string) string {
	if Valid(configured) {
		return configured
	}
	if Valid(host) {
		return host
	}
	return "UTC"
}

// Location returns the *time.Location for zone, or time.Local if zone is
// empty or cannot be loaded.
func Location(zone string) *time.Location {
	if Valid(zone) {
		if loc, err := time.LoadLocation(zone); err == nil {
			return loc
		}
	}
	return time.Local
}
