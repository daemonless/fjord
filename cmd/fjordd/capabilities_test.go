package main

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/manifest"
)

func mkdirAllForTest(paths ...string) error {
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func symlinkForTest(target, link string) error {
	return os.Symlink(target, link)
}

func TestElevatedCapabilitiesDetection(t *testing.T) {
	cfg := elevatedConfig{
		AppDataLocations: []string{"/srv/fjord/apps"},
		FolderSets: []FolderSet{
			{Folders: []string{"/mnt/media/movies"}},
		},
	}

	compose := `
services:
  app:
    image: ghcr.io/example/app:latest
    privileged: yes
    network_mode: host
    pid_mode: host
    ipc: host
    userns_mode: host
    cap_add:
      - NET_ADMIN
      - sys_time
    devices:
      - /dev/dri:/dev/dri
    annotations:
      org.freebsd.jail.allow.raw_sockets: "true"
      org.freebsd.jail.allow.mlock: "true"
      org.freebsd.jail.allow.sysvipc: "true"
      org.freebsd.jail.allow.mount.devfs: "true"
      org.freebsd.jail.vnet: "true"
    volumes:
      - ${CONFIG_PATH}:/config
      - ${MOVIES_PATH}:/movies
      - ${OUTSIDE_PATH}:/outside
      - /etc/localtime:/etc/localtime:ro
      - named-vol:/cache
      - hostbind:/hostbind
volumes:
  named-vol:
  hostbind:
    driver: local
    driver_opts:
      type: none
      o: bind
      device: /etc
`
	env := map[string]string{
		"CONFIG_PATH":  "/srv/fjord/apps/demo/config",
		"MOVIES_PATH":  "/mnt/media/movies",
		"OUTSIDE_PATH": "/var/run/podman.sock",
	}

	got := elevatedCapabilities(elevatedSpec{Compose: compose, Env: env}, cfg)
	want := []string{
		"bind:/etc",
		"bind:/var/run/podman.sock",
		"cap_add:NET_ADMIN",
		"cap_add:SYS_TIME",
		"device:/dev/dri",
		"ipc:host",
		"jail_option:allow.mlock",
		"jail_option:allow.mount.devfs",
		"jail_option:allow.raw_sockets",
		"jail_option:allow.sysvipc",
		"network_mode:host",
		"pid:host",
		"privileged",
		"userns_mode:host",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("elevatedCapabilities = %v, want %v", got, want)
	}
}

func TestElevatedCapabilitiesManagedAndTraversal(t *testing.T) {
	cfg := elevatedConfig{
		AppDataLocations: []string{"/srv/fjord/apps"},
		FolderSets:       []FolderSet{{Folders: []string{"/mnt/media"}}},
	}

	safe := `
services:
  app:
    image: ghcr.io/example/app:latest
    volumes:
      - /srv/fjord/apps/demo/config:/config
      - /mnt/media/tv:/tv:ro
      - /etc/localtime:/etc/localtime:ro
      - cache:/cache
      - nfs:/remote
volumes:
  cache:
  nfs:
    driver: local
    driver_opts:
      type: nfs
      o: addr=10.0.0.2
      device: :/exports/media
`
	if got := elevatedCapabilities(elevatedSpec{Compose: safe}, cfg); len(got) != 0 {
		t.Fatalf("expected no elevated caps for managed mounts, got %v", got)
	}

	traversal := `
services:
  app:
    image: ghcr.io/example/app:latest
    volumes:
      - ${APP_DATA}/../../etc:/host-etc
`
	got := elevatedCapabilities(elevatedSpec{
		Compose: traversal,
		Env:     map[string]string{"APP_DATA": "/srv/fjord/apps/demo"},
	}, cfg)
	if !reflect.DeepEqual(got, []string{"bind:/srv/fjord/etc"}) {
		t.Fatalf("traversal got %v, want [bind:/srv/fjord/etc]", got)
	}
}

func TestElevatedCapabilitiesDirectorAndDiff(t *testing.T) {
	cfg := elevatedConfig{AppDataLocations: []string{"/srv/fjord/apps"}}

	prev := elevatedSpec{
		Compose: `
services:
  app:
    image: ghcr.io/example/app:latest
    privileged: true
    volumes:
      - /opt/custom:/custom
`,
		Env: map[string]string{"TZ": "UTC"},
	}
	sameCapsEnvEdit := elevatedSpec{
		Compose: prev.Compose,
		Env:     map[string]string{"TZ": "America/New_York"},
	}
	if added := newElevatedCapabilities(prev, sameCapsEnvEdit, cfg); len(added) != 0 {
		t.Fatalf("env-only edit should add no elevated caps, got %v", added)
	}

	addedCap := elevatedSpec{
		Compose: prev.Compose + "    network_mode: host\n",
		Env:     prev.Env,
	}
	if added := newElevatedCapabilities(prev, addedCap, cfg); !reflect.DeepEqual(added, []string{"network_mode:host"}) {
		t.Fatalf("added = %v, want [network_mode:host]", added)
	}

	director := `
options:
  - ip4_inherit
  - allow.raw_sockets
services:
  web:
    options:
      - allow.mlock=true
volumes:
  data:
    device: !ENV '${DATA_DIR}'
`
	gotDir := elevatedCapabilities(elevatedSpec{
		Director: director,
		Env:      map[string]string{"DATA_DIR": "/etc/secret"},
	}, cfg)
	wantDir := []string{
		"bind:/etc/secret",
		"jail_option:allow.mlock",
		"jail_option:allow.raw_sockets",
		"network_mode:host",
	}
	if !reflect.DeepEqual(gotDir, wantDir) {
		t.Fatalf("director elevatedCapabilities = %v, want %v", gotDir, wantDir)
	}
}

func TestElevatedCapabilitiesEnvQuotingAndInterpolation(t *testing.T) {
	cfg := elevatedConfig{AppDataLocations: []string{"/srv/fjord/apps"}}
	env := parseCapabilityEnv(`
# comment
PWN="/"
SINGLE='/etc'
export EXP=/var/run/podman.sock # inline comment
CHAIN=${SINGLE}
PRIV="true"
NET='host'
ALLOW="1"
VOLTYPE="BIND"
SEC='seccomp:unconfined'
CG=host
UTS=host
`)
	compose := `
services:
  app:
    image: alpine:latest
    privileged: ${PRIV}
    network_mode: ${NET}
    cgroup: ${CG}
    uts: ${UTS}
    security_opt:
      - ${SEC}
      - label:disable
      - apparmor=unconfined
      - systempaths=unconfined
      - unmask=/proc/kcore
    annotations:
      - org.freebsd.jail.allow.raw_sockets=${ALLOW}
      - org.freebsd.jail.vnet=inherit
      - org.freebsd.jail.enforce_statfs=0
      - org.freebsd.jail.devfs_ruleset=0
    volumes:
      - ${PWN}:/mnt/root
      - ${EXP}:/mnt/sock
      - type: ${VOLTYPE}
        source: ${CHAIN}
        target: /mnt/etc
      - ${UNSET:-${SINGLE}}:/mnt/nested
      - ${MISSING:=/opt/fallback}:/mnt/default
`
	got := elevatedCapabilities(elevatedSpec{Compose: compose, Env: env}, cfg)
	want := []string{
		"bind:/",
		"bind:/etc",
		"bind:/opt/fallback",
		"bind:/var/run/podman.sock",
		"cgroup:host",
		"jail_option:allow.raw_sockets",
		"jail_option:devfs_ruleset=0",
		"jail_option:enforce_statfs=0",
		"network_mode:host",
		"privileged",
		"security_opt:apparmor=unconfined",
		"security_opt:label=disable",
		"security_opt:seccomp=unconfined",
		"security_opt:systempaths=unconfined",
		"security_opt:unmask=/proc/kcore",
		"uts:host",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env quoting/interpolation caps = %v, want %v", got, want)
	}
}

func TestElevatedCapabilitiesMergeKeysDriverOptsDevicesAndShortSpec(t *testing.T) {
	cfg := elevatedConfig{AppDataLocations: []string{"/srv/fjord/apps"}}
	compose := `
x-base: &base
  privileged: true
  volumes:
    - /etc:/from-anchor:ro
services:
  app:
    <<: *base
    image: alpine:latest
    devices:
      - source: /dev/fuse
        target: /dev/fuse
    volumes:
      - ${BIND_SPEC}
      - rb:/rb
  worker:
    <<: *base
    image: alpine:latest
volumes:
  rb:
    driver: local
    driver_opts:
      type: ${DRV_TYPE}
      o: ${DRV_OPT}
      device: ""
`
	env := map[string]string{
		"BIND_SPEC": "/var/log:/logs:ro",
		"DRV_TYPE":  "local",
		"DRV_OPT":   "ro,rbind",
	}
	got := elevatedCapabilities(elevatedSpec{Compose: compose, Env: env}, cfg)
	want := []string{
		"bind:/etc",
		"bind:/var/log",
		"bind:rb",
		"device:/dev/fuse",
		"privileged",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge/driver_opts/devices caps = %v, want %v", got, want)
	}
}

func TestElevatedCapabilitiesPrefixBoundaryAndRelativePaths(t *testing.T) {
	root := t.TempDir()
	stackDir := root + "/stacks/demo"
	appsDir := root + "/apps"
	if err := mkdirAllForTest(stackDir+"/data", appsDir+"/demo"); err != nil {
		t.Fatal(err)
	}
	if err := symlinkForTest("/etc", stackDir+"/escape"); err != nil {
		t.Fatal(err)
	}
	cfg := elevatedConfig{AppDataLocations: []string{appsDir}}

	// Safe clean relative subpath inside StackDir.
	safe := `
services:
  app:
    image: alpine:latest
    volumes:
      - ./data:/data
      - ` + appsDir + `/demo/config:/config
`
	if got := elevatedCapabilities(elevatedSpec{Compose: safe, StackDir: stackDir}, cfg); len(got) != 0 {
		t.Fatalf("expected clean ./data and managed app dir to be safe, got %v", got)
	}

	// Prefix boundary collision (/apps-evil must not match /apps), traversal,
	// stack control files, "." root, and symlink escape must all be flagged.
	unsafe := `
services:
  app:
    image: alpine:latest
    volumes:
      - ` + appsDir + `-evil/data:/evil
      - ../../etc:/host-etc
      - ./escape:/escape
      - ./compose.yaml:/c.yaml
      - .:/stackdir
`
	got := elevatedCapabilities(elevatedSpec{Compose: unsafe, StackDir: stackDir}, cfg)
	want := []string{
		"bind:.",
		"bind:../../etc",
		"bind:" + appsDir + "-evil/data",
		"bind:compose.yaml",
		"bind:escape",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("boundary/relative caps = %v, want %v", got, want)
	}
}

func TestElevatedCapabilitiesDirectorInlineAndOptions(t *testing.T) {
	cfg := elevatedConfig{AppDataLocations: []string{"/srv/fjord/apps"}}
	director := `
options:
  - enforce_statfs=0
  - devfs_ruleset=0
services:
  web:
    volumes:
      - /etc:/host-etc
      - ${SRC_DIR}:/mnt
volumes:
  alt:
    source: /var/db
`
	got := elevatedCapabilities(elevatedSpec{
		Director: director,
		Env:      map[string]string{"SRC_DIR": "/opt/secret"},
	}, cfg)
	want := []string{
		"bind:/etc",
		"bind:/opt/secret",
		"bind:/var/db",
		"jail_option:devfs_ruleset=0",
		"jail_option:enforce_statfs=0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("director inline/options caps = %v, want %v", got, want)
	}
}

func TestElevatedCapabilitiesBypassesAndEscalations(t *testing.T) {
	cfg := elevatedConfig{AppDataLocations: []string{"/srv/fjord/apps"}}

	// B1-3: services-level << merge key, secrets/configs file, env_file, build, and 6-hop .env chain.
	bypassCompose := `
x-svcs: &priv_svcs
  pwn:
    image: alpine:latest
    privileged: true
    env_file:
      - ../other-stack/.env
    build:
      context: /root
    volumes:
      - ${V6}:/host-etc
services:
  <<: *priv_svcs
secrets:
  auth:
    file: /var/db/fjord/fjord-auth.json
configs:
  cfg:
    file: /etc/hosts
`
	env6 := map[string]string{
		"V1": "/etc",
		"V2": "${V1}",
		"V3": "${V2}",
		"V4": "${V3}",
		"V5": "${V4}",
		"V6": "${V5}",
	}
	got := elevatedCapabilities(elevatedSpec{Compose: bypassCompose, Env: env6}, cfg)
	for _, wantTok := range []string{
		"privileged",
		"bind:/etc",
		"bind:../other-stack/.env",
		"bind:/root",
		"bind:/var/db/fjord/fjord-auth.json",
		"bind:/etc/hosts",
	} {
		found := false
		for _, tok := range got {
			if tok == wantTok {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing %q in elevatedCapabilities = %v", wantTok, got)
		}
	}

	// Unexpanded cyclic $ variable in volume source is flagged.
	cycleCompose := "services:\n  app:\n    image: alpine\n    volumes:\n      - ${A}:/mnt\n"
	cycleEnv := map[string]string{"A": "${B}", "B": "${A}"}
	if cycleCaps := elevatedCapabilities(elevatedSpec{Compose: cycleCompose, Env: cycleEnv}, cfg); len(cycleCaps) == 0 {
		t.Fatal("expected cyclic unexpanded volume source to be flagged")
	}

	// B1-4: Makejail, director host directives, :ro -> :rw escalation, service copy, and exec change.
	dirHost := `
services:
  app:
    makejail: gh+AppJail-makejails/demo
    options:
      - device: 'path * unhide'
      - fstab: '/etc /mnt nullfs rw'
      - template: '/etc/evil.conf'
`
	dirCaps := elevatedCapabilities(elevatedSpec{Director: dirHost, Makejail: "CMD --local id"}, cfg)
	for _, wantTok := range []string{
		"makejail",
		"director_makejail:app",
		"director_option:device",
		"director_option:fstab",
		"director_option:template",
	} {
		found := false
		for _, tok := range dirCaps {
			if tok == wantTok {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing %q in director caps = %v", wantTok, dirCaps)
		}
	}

	// Editing Makejail content triggers newElevatedCapabilities.
	if added := newElevatedCapabilities(
		elevatedSpec{Makejail: "CMD echo a"},
		elevatedSpec{Makejail: "CMD --local id"},
		cfg,
	); len(added) == 0 {
		t.Fatal("editing Makejail should require step-up")
	}

	// Upgrading :ro -> :rw requires step-up, while downgrading :rw -> :ro does not.
	roSpec := elevatedSpec{Compose: "services:\n  app:\n    image: alpine\n    volumes:\n      - /var/log:/logs:ro\n"}
	rwSpec := elevatedSpec{Compose: "services:\n  app:\n    image: alpine\n    volumes:\n      - /var/log:/logs:rw\n"}
	if added := newElevatedCapabilities(roSpec, rwSpec, cfg); len(added) == 0 {
		t.Fatal("upgrading :ro -> :rw should require step-up")
	}
	if added := newElevatedCapabilities(rwSpec, roSpec, cfg); len(added) != 0 {
		t.Fatalf("downgrading :rw -> :ro should not require step-up, got %v", added)
	}

	// Copying privileged: true to a second service requires step-up.
	onePriv := elevatedSpec{Compose: "services:\n  a:\n    image: alpine\n    privileged: true\n  b:\n    image: alpine\n"}
	twoPriv := elevatedSpec{Compose: "services:\n  a:\n    image: alpine\n    privileged: true\n  b:\n    image: alpine\n    privileged: true\n"}
	if added := newElevatedCapabilities(onePriv, twoPriv, cfg); len(added) == 0 {
		t.Fatal("copying privileged: true to second service should require step-up")
	}

	// Changing image on an already-privileged service requires step-up.
	imgSwap := elevatedSpec{Compose: "services:\n  a:\n    image: evil/shell:latest\n    privileged: true\n  b:\n    image: alpine\n"}
	if added := newElevatedCapabilities(onePriv, imgSwap, cfg); len(added) == 0 {
		t.Fatal("changing image on privileged service should require step-up")
	}
}

func TestCapabilitiesParityCLIAndServer(t *testing.T) {
	cfg := elevatedConfig{AppDataLocations: []string{"/srv/fjord/apps"}}

	cases := []struct {
		name          string
		compose       string
		director      string
		makejail      string
		env           map[string]string
		vars          []manifest.Var
		wantServerTok string
		wantCLISubstr string
		wantBothEmpty bool
		wantCLIEmpty  bool
	}{
		{
			name: "safe managed stack",
			compose: `
services:
  app:
    image: alpine:latest
    volumes:
      - /srv/fjord/apps/demo/config:/config
      - /etc/localtime:/etc/localtime:ro
      - cache:/cache
volumes:
  cache:
`,
			wantBothEmpty: true,
		},
		{
			name: "privileged via YAML merge key and env var",
			compose: `
x-base: &base
  privileged: ${PRIV}
services:
  app:
    <<: *base
    image: alpine:latest
`,
			env:           map[string]string{"PRIV": "yes"},
			vars:          []manifest.Var{{Name: "PRIV", Default: "yes"}},
			wantServerTok: "privileged",
			wantCLISubstr: "privileged: true",
		},
		{
			name: "cap_add and network_mode host",
			compose: `
services:
  app:
    image: alpine:latest
    network_mode: host
    cap_add:
      - NET_ADMIN
`,
			wantServerTok: "cap_add:NET_ADMIN",
			wantCLISubstr: "cap_add (NET_ADMIN)",
		},
		{
			name: "network_mode host parity",
			compose: `
services:
  app:
    image: alpine:latest
    network_mode: host
`,
			wantServerTok: "network_mode:host",
			wantCLISubstr: "network_mode: host",
		},
		{
			name: "devices long mapping syntax",
			compose: `
services:
  app:
    image: alpine:latest
    devices:
      - source: /dev/fuse
        target: /dev/fuse
`,
			wantServerTok: "device:/dev/fuse",
			wantCLISubstr: "devices (/dev/fuse)",
		},
		{
			name: "security_opt unconfined",
			compose: `
services:
  app:
    image: alpine:latest
    security_opt:
      - seccomp:unconfined
`,
			wantServerTok: "security_opt:seccomp=unconfined",
			wantCLISubstr: "security_opt (seccomp=unconfined)",
		},
		{
			name: "FreeBSD jail annotations with vnet inherit and raw_sockets",
			compose: `
services:
  app:
    image: alpine:latest
    annotations:
      - org.freebsd.jail.allow.raw_sockets=true
      - org.freebsd.jail.vnet=inherit
`,
			wantServerTok: "jail_option:allow.raw_sockets",
			wantCLISubstr: "annotations (org.freebsd.jail.allow.raw_sockets)",
		},
		{
			name: "allow.mlock enforced on server and exempt in CLI preview",
			compose: `
services:
  radarr:
    image: ghcr.io/daemonless/radarr:latest
    annotations:
      org.freebsd.jail.allow.mlock: "true"
`,
			wantServerTok: "jail_option:allow.mlock",
			wantCLIEmpty:  true,
		},
		{
			name: "env_file outside stack",
			compose: `
services:
  app:
    image: alpine:latest
    env_file:
      - ../other-stack/.env
`,
			wantServerTok: "bind:../other-stack/.env",
			wantCLISubstr: "bind mount ../other-stack/.env",
		},
		{
			name: "build context and secrets/configs host files",
			compose: `
services:
  app:
    build:
      context: /root
secrets:
  auth:
    file: /var/db/fjord/fjord-auth.json
configs:
  cfg:
    file: /etc/hosts
`,
			wantServerTok: "bind:/var/db/fjord/fjord-auth.json",
			wantCLISubstr: "bind mount /var/db/fjord/fjord-auth.json",
		},
		{
			name: "6-hop env chain host bind mount",
			compose: `
services:
  app:
    image: alpine:latest
    volumes:
      - ${V6}:/host-etc
`,
			env: map[string]string{
				"V1": "/etc",
				"V2": "${V1}",
				"V3": "${V2}",
				"V4": "${V3}",
				"V5": "${V4}",
				"V6": "${V5}",
			},
			vars: []manifest.Var{
				{Name: "V1", Default: "/etc"},
				{Name: "V2", Default: "${V1}"},
				{Name: "V3", Default: "${V2}"},
				{Name: "V4", Default: "${V3}"},
				{Name: "V5", Default: "${V4}"},
				{Name: "V6", Default: "${V5}"},
			},
			wantServerTok: "bind:/etc",
			wantCLISubstr: "bind mount /etc",
		},
		{
			name: "top-level volume rbind driver_opts",
			compose: `
services:
  app:
    image: alpine:latest
    volumes:
      - rb:/rb
volumes:
  rb:
    driver: local
    driver_opts:
      type: local
      o: ro,rbind
      device: /etc
`,
			wantServerTok: "bind:/etc",
			wantCLISubstr: "bind mount /etc",
		},
		{
			name: "AppJail director device/fstab and Makejail CMD/COPY",
			director: `
services:
  app:
    options:
      - device: 'path * unhide'
      - fstab: '/etc /mnt nullfs rw'
`,
			makejail:      "CMD --local id\nCOPY ./app /app\n",
			wantServerTok: "makejail",
			wantCLISubstr: "Makejail",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serverCaps := elevatedCapabilities(elevatedSpec{
				Compose:  tc.compose,
				Director: tc.director,
				Makejail: tc.makejail,
				Env:      tc.env,
			}, cfg)
			cliCaps := detectHostCapabilities(capabilityCheckInput{
				Compose:          tc.compose,
				Director:         tc.director,
				Makejail:         tc.makejail,
				Variables:        tc.vars,
				AppDataLocations: cfg.AppDataLocations,
			})

			if tc.wantBothEmpty {
				if len(serverCaps) != 0 || len(cliCaps) != 0 {
					t.Fatalf("expected both empty; server=%v cli=%v", serverCaps, cliCaps)
				}
				return
			}

			foundServer := false
			for _, tok := range serverCaps {
				if tok == tc.wantServerTok {
					foundServer = true
					break
				}
			}
			if !foundServer {
				t.Errorf("server caps = %v, want token %q", serverCaps, tc.wantServerTok)
			}

			if tc.wantCLIEmpty {
				if len(cliCaps) != 0 {
					t.Errorf("cli caps = %v, want empty", cliCaps)
				}
				return
			}

			foundCLI := false
			for _, label := range cliCaps {
				if strings.Contains(label, tc.wantCLISubstr) {
					foundCLI = true
					break
				}
			}
			if !foundCLI {
				t.Errorf("cli caps = %v, want label containing %q", cliCaps, tc.wantCLISubstr)
			}
		})
	}
}
