package main

import (
	"reflect"
	"testing"

	"github.com/daemonless/fjord/pkg/manifest"
)

func TestNormalizePosixPath(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"/a/b/../etc", "/a/etc"},
		{"/containers/../etc", "/etc"},
		{"/srv/fjord/apps/../../etc", "/srv/etc"},
		{"/srv/fjord/apps/../../../etc", "/etc"},
		{"/", "/"},
	}
	for _, tc := range cases {
		if got := normalizePosixPath(tc.in); got != tc.want {
			t.Errorf("normalizePosixPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsTruthyYamlBool(t *testing.T) {
	truthy := []any{true, "true", "yes", "YES", "on", `"on"`, 1, "1"}
	for _, v := range truthy {
		if !isTruthyYamlBool(v) {
			t.Errorf("isTruthyYamlBool(%#v) = false, want true", v)
		}
	}
	falsy := []any{false, "no", "off", 0, "0", ""}
	for _, v := range falsy {
		if isTruthyYamlBool(v) {
			t.Errorf("isTruthyYamlBool(%#v) = true, want false", v)
		}
	}
}

func TestDetectHostCapabilitiesPrivilegedCapsDevicesNamespaces(t *testing.T) {
	compose := `
services:
  agent:
    image: ghcr.io/example/agent:latest
    privileged: true
    pid: host
    ipc: host
    userns_mode: host
    network_mode: host
    cap_add:
      - NET_ADMIN
      - SYS_TIME
    devices:
      - /dev/dri:/dev/dri
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - /etc/localtime:/etc/localtime:ro
`
	got := detectHostCapabilities(capabilityCheckInput{
		Compose:          compose,
		AppDataLocations: []string{"/srv/fjord/apps"},
	})
	want := []string{
		"privileged: true",
		"cap_add (NET_ADMIN, SYS_TIME)",
		"devices (/dev/dri)",
		"pid: host",
		"ipc: host",
		"userns_mode: host",
		"network_mode: host",
		"bind mount /var/run/docker.sock",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestDetectHostCapabilitiesModesAndYamlBools(t *testing.T) {
	compose := `
services:
  agent:
    image: ghcr.io/example/agent:latest
    privileged: yes
    pid_mode: "host"
    ipc_mode: 'host'
`
	got := detectHostCapabilities(capabilityCheckInput{Compose: compose})
	want := []string{"privileged: true", "pid: host", "ipc: host"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	composeOn := `
services:
  agent:
    image: ghcr.io/example/agent:latest
    privileged: "on"
`
	gotOn := detectHostCapabilities(capabilityCheckInput{Compose: composeOn})
	if !reflect.DeepEqual(gotOn, []string{"privileged: true"}) {
		t.Fatalf("got %v, want [privileged: true]", gotOn)
	}
}

func TestDetectHostCapabilitiesOffHostExemption(t *testing.T) {
	compose := `
services:
  actual:
    image: ghcr.io/example/actual:latest
    network_mode: host
`
	if got := detectHostCapabilities(capabilityCheckInput{
		Compose:          compose,
		AppDataLocations: []string{"/srv/fjord/apps"},
	}); !reflect.DeepEqual(got, []string{"network_mode: host"}) {
		t.Fatalf("got %v, want [network_mode: host]", got)
	}
	if got := detectHostCapabilities(capabilityCheckInput{
		Compose:          compose,
		AppDataLocations: []string{"/srv/fjord/apps"},
		OffHost:          []string{"actual"},
	}); len(got) != 0 {
		t.Fatalf("expected offHost exemption, got %v", got)
	}
}

func TestDetectHostCapabilitiesJailAnnotations(t *testing.T) {
	compose := `
services:
  radarr:
    image: ghcr.io/example/radarr:latest
    annotations:
      org.freebsd.jail.allow.mlock: "true"
      org.freebsd.jail.vnet: "true"
`
	if got := detectHostCapabilities(capabilityCheckInput{
		Compose:          compose,
		AppDataLocations: []string{"/srv/fjord/apps"},
	}); len(got) != 0 {
		t.Fatalf("expected mlock and vnet to be exempt, got %v", got)
	}

	composeSysvipc := `
services:
  pg:
    image: ghcr.io/example/pg:latest
    annotations:
      org.freebsd.jail.allow.mlock: "true"
      org.freebsd.jail.allow.sysvipc: "true"
`
	got := detectHostCapabilities(capabilityCheckInput{
		Compose:          composeSysvipc,
		AppDataLocations: []string{"/srv/fjord/apps"},
	})
	want := []string{"annotations (org.freebsd.jail.allow.sysvipc)"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestDetectHostCapabilitiesAllowedPathsAndUserChose(t *testing.T) {
	compose := `
services:
  radarr:
    image: ghcr.io/example/radarr:latest
    volumes:
      - ${CONFIG_PATH}:/config
      - ${MOVIES_PATH}:/movies
      - ${DOWNLOADS_PATH}:/downloads
      - /etc/localtime:/etc/localtime:ro
      - cache-data:/cache
`
	if got := detectHostCapabilities(capabilityCheckInput{
		Compose: compose,
		Values: map[string]string{
			"CONFIG_PATH":    "/srv/fjord/apps/radarr/config",
			"MOVIES_PATH":    "/mnt/media/movies",
			"DOWNLOADS_PATH": "/mnt/scratch/downloads",
		},
		AppDataLocations: []string{"/srv/fjord/apps"},
		FolderSets: []FolderSet{
			{Folders: []string{"/mnt/media/movies", "/mnt/scratch/downloads"}},
		},
	}); len(got) != 0 {
		t.Fatalf("expected allowed paths to pass, got %v", got)
	}

	composeCatalog := `
services:
  app:
    image: ghcr.io/example/app:latest
    volumes:
      - ${SOCK_PATH}:/var/run/podman.sock
`
	gotCatalog := detectHostCapabilities(capabilityCheckInput{
		Compose: composeCatalog,
		Variables: []manifest.Var{
			{Name: "SOCK_PATH", Type: "path", Default: "/var/run/podman/podman.sock"},
		},
		Paths:            map[string][]string{"SOCK_PATH": {"/var/run/podman/podman.sock"}},
		AppDataLocations: []string{"/srv/fjord/apps"},
	})
	if !reflect.DeepEqual(gotCatalog, []string{"bind mount /var/run/podman/podman.sock"}) {
		t.Fatalf("got %v, want [bind mount /var/run/podman/podman.sock]", gotCatalog)
	}

	if gotUser := detectHostCapabilities(capabilityCheckInput{
		Compose: composeCatalog,
		Variables: []manifest.Var{
			{Name: "SOCK_PATH", Type: "path", Default: "/var/run/podman/podman.sock"},
		},
		Paths:            map[string][]string{"SOCK_PATH": {"/tmp/custom.sock"}},
		UserVars:         map[string]bool{"SOCK_PATH": true},
		AppDataLocations: []string{"/srv/fjord/apps"},
	}); len(gotUser) != 0 {
		t.Fatalf("expected user-chosen path to be exempt, got %v", gotUser)
	}
}

func TestDetectHostCapabilitiesTraversalAndNamedBind(t *testing.T) {
	cases := []struct {
		name  string
		input capabilityCheckInput
		want  []string
	}{
		{
			name: "literal traversal",
			input: capabilityCheckInput{
				Compose: `
services:
  app:
    image: ghcr.io/example/app:latest
    volumes:
      - /srv/fjord/apps/../etc:/host-etc
`,
				AppDataLocations: []string{"/srv/fjord/apps"},
			},
			want: []string{"bind mount /srv/fjord/etc"},
		},
		{
			name: "variable traversal even when user chose",
			input: capabilityCheckInput{
				Compose: `
services:
  app:
    image: ghcr.io/example/app:latest
    volumes:
      - ${APP_DATA}/../../etc:/etc
`,
				Values:           map[string]string{"APP_DATA": "/srv/apps"},
				UserVars:         map[string]bool{"APP_DATA": true},
				AppDataLocations: []string{"/srv/apps"},
			},
			want: []string{"bind mount /etc"},
		},
		{
			name: "placeholder traversal",
			input: capabilityCheckInput{
				Compose: `
services:
  app:
    image: ghcr.io/example/app:latest
    volumes:
      - "{{appdata}}/../../../etc:/host-etc"
`,
				AppDataLocations: []string{"/srv/fjord/apps"},
			},
			want: []string{"bind mount /etc"},
		},
		{
			name: "top-level volume bind driver_opts",
			input: capabilityCheckInput{
				Compose: `
services:
  app:
    image: ghcr.io/example/app:latest
    volumes:
      - hostroot:/mnt
volumes:
  hostroot:
    driver: local
    driver_opts:
      type: none
      o: bind
      device: /
`,
				AppDataLocations: []string{"/srv/fjord/apps"},
			},
			want: []string{"bind mount /"},
		},
		{
			name: "zfs_dataset relative name exempt",
			input: capabilityCheckInput{
				Compose: `
services:
  app:
    image: ghcr.io/example/app:latest
    volumes:
      - ${DATA_DS}:/data
`,
				Variables: []manifest.Var{
					{Name: "DATA_DS", Type: "zfs_dataset", Default: "data"},
				},
				AppDataLocations: []string{"/srv/fjord/apps"},
			},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := detectHostCapabilities(tc.input)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDetectHostCapabilitiesChoices(t *testing.T) {
	compose := `
services:
  app:
    image: ghcr.io/example/app:latest
  helper:
    image: ghcr.io/example/helper:latest
    privileged: true
`
	choices := []manifest.Choice{
		{
			ID:      "mode",
			Default: "safe",
			Options: []manifest.Option{
				{ID: "safe", Drop: []string{"helper"}},
				{
					ID:       "hw",
					Drop:     []string{"helper"},
					Services: "worker:\n  image: ghcr.io/example/worker:latest\n  devices:\n    - /dev/dri:/dev/dri\n",
				},
			},
		},
	}

	if got := detectHostCapabilities(capabilityCheckInput{
		Compose: compose,
		Choices: choices,
		Picks:   map[string]string{"mode": "safe"},
	}); len(got) != 0 {
		t.Fatalf("safe choice should drop helper and have no caps, got %v", got)
	}

	if got := detectHostCapabilities(capabilityCheckInput{
		Compose: compose,
		Choices: choices,
		Picks:   map[string]string{"mode": "hw"},
	}); !reflect.DeepEqual(got, []string{"devices (/dev/dri)"}) {
		t.Fatalf("hw choice got %v, want [devices (/dev/dri)]", got)
	}
}
