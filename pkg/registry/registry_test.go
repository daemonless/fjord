package registry

import "testing"

func TestManifestRef(t *testing.T) {
	for _, c := range []struct{ image, host, repo, ref string }{
		{"ghcr.io/daemonless/radarr:latest", "ghcr.io", "daemonless/radarr", "latest"},
		{"ghcr.io/daemonless/radarr", "ghcr.io", "daemonless/radarr", "latest"},
		{"ghcr.io/daemonless/radarr:5.1@sha256:abcd", "ghcr.io", "daemonless/radarr", "sha256:abcd"},
		{"ghcr.io/daemonless/radarr@sha256:abcd", "ghcr.io", "daemonless/radarr", "sha256:abcd"},
		{"registry.lan:5000/app:2", "registry.lan:5000", "app", "2"},
	} {
		h, r, ref := manifestRef(c.image)
		if h != c.host || r != c.repo || ref != c.ref {
			t.Errorf("%s: got %s %s %s, want %s %s %s", c.image, h, r, ref, c.host, c.repo, c.ref)
		}
	}
}

func TestPickPlatform(t *testing.T) {
	entry := func(osName, arch, digest string) indexEntry {
		var e indexEntry
		e.Digest = digest
		e.Platform.OS = osName
		e.Platform.Architecture = arch
		return e
	}

	// On FreeBSD, when no freebsd/amd64 manifest exists, linux/amd64 must win
	// over windows/amd64 even when windows/amd64 is listed first.
	winFirst := []indexEntry{
		entry("windows", "amd64", "sha256:win"),
		entry("linux", "arm64", "sha256:linux-arm"),
		entry("linux", "amd64", "sha256:linux-amd"),
	}
	if got := pickPlatform(winFirst, "freebsd", "amd64"); got != "sha256:linux-amd" {
		t.Fatalf("pickPlatform(freebsd/amd64, win-first) = %q, want sha256:linux-amd", got)
	}

	// Exact freebsd/amd64 still beats linux/amd64 and windows/amd64.
	withFreeBSD := append([]indexEntry{}, winFirst...)
	withFreeBSD = append(withFreeBSD, entry("freebsd", "amd64", "sha256:fbsd-amd"))
	if got := pickPlatform(withFreeBSD, "freebsd", "amd64"); got != "sha256:fbsd-amd" {
		t.Fatalf("pickPlatform(freebsd/amd64, exact) = %q, want sha256:fbsd-amd", got)
	}

	// OS-less / arbitrary-OS arch fallback still works when neither freebsd nor linux matches.
	archOnly := []indexEntry{
		entry("", "arm64", "sha256:arm"),
		entry("", "amd64", "sha256:amd"),
	}
	if got := pickPlatform(archOnly, "freebsd", "amd64"); got != "sha256:amd" {
		t.Fatalf("pickPlatform(freebsd/amd64, arch-only) = %q, want sha256:amd", got)
	}

	// Linux host picks exact linux/amd64 even when windows/amd64 is first.
	if got := pickPlatform(winFirst, "linux", "amd64"); got != "sha256:linux-amd" {
		t.Fatalf("pickPlatform(linux/amd64, win-first) = %q, want sha256:linux-amd", got)
	}
}
