package compose

import (
	"strings"
	"testing"
)

func TestSetServicePlatforms(t *testing.T) {
	in := `# header comment
services:
  app:
    image: lscr.io/linuxserver/plex:latest
    ports:
      - "32400:32400"
  pinned:
    image: ghcr.io/example/pinned:latest
    platform: linux/amd64
  native:
    image: ghcr.io/daemonless/radarr:latest
`
	out, err := SetServicePlatforms(in, map[string]string{
		"app":    "linux/amd64",
		"pinned": "linux/arm64",
	})
	if err != nil {
		t.Fatalf("SetServicePlatforms: %v", err)
	}
	if !strings.Contains(out, "# header comment") {
		t.Errorf("lost comment:\n%s", out)
	}

	svcs := ParseServices(out, nil)
	byName := map[string]Service{}
	for _, s := range svcs {
		byName[s.Name] = s
	}
	if byName["app"].Platform != "linux/amd64" {
		t.Errorf("app platform = %q, want linux/amd64", byName["app"].Platform)
	}
	if byName["pinned"].Platform != "linux/amd64" {
		t.Errorf("existing platform overwritten: got %q, want linux/amd64", byName["pinned"].Platform)
	}
	if byName["native"].Platform != "" {
		t.Errorf("unrelated service got platform = %q", byName["native"].Platform)
	}

	// Idempotent second call returns identical YAML.
	again, err := SetServicePlatforms(out, map[string]string{"app": "linux/amd64"})
	if err != nil {
		t.Fatalf("idempotent call: %v", err)
	}
	if again != out {
		t.Errorf("idempotent call modified output:\ngot:\n%s\nwant:\n%s", again, out)
	}
}
