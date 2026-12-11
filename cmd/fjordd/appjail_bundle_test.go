package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daemonless/fjord/pkg/manifest"
)

const testDirector = `services:
  bazarr:
    name: bazarr
    volumes:
      - CONFIG: /config
      - MOVIES_PATH: /movies
      - TV_PATH: /tv
volumes:
  CONFIG:
    device: !ENV '${CONFIG}'
  MOVIES_PATH:
    device: !ENV '${MOVIES_PATH}'
  TV_PATH:
    device: !ENV '${TV_PATH}'
`

// A variable given several folders is rendered as sub-mounts in the compose;
// the director volume must expand to one per folder, not be pruned.
func TestMaterializeDirectorExpandsMultiFolder(t *testing.T) {
	container2host := map[string]string{
		"/config":       "/containers/bazarr/config",
		"/movies/alice": "/mnt/home/alice/movies",
		"/movies/other": "/mnt/other/movies",
		// /tv unresolved -> pruned
	}
	out, placeholders, allVol, err := materializeDirector(testDirector, "7", container2host, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"CONFIG":        "/containers/bazarr/config",
		"MOVIES_PATH_1": "/mnt/home/alice/movies",
		"MOVIES_PATH_2": "/mnt/other/movies",
	} {
		if placeholders[k] != want {
			t.Errorf("%s = %q, want %q", k, placeholders[k], want)
		}
	}
	if _, ok := placeholders["MOVIES_PATH"]; ok {
		t.Error("original MOVIES_PATH should be replaced by its sub-mounts")
	}
	if !allVol["MOVIES_PATH"] || !allVol["TV_PATH"] {
		t.Error("original placeholders must stay in allVol so the .env writer drops them")
	}
	for _, want := range []string{
		"name: 7_bazarr",
		"- MOVIES_PATH_1: /movies/alice",
		"- MOVIES_PATH_2: /movies/other",
		"device: !ENV '${MOVIES_PATH_1}'",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("director.yml missing %q:\n%s", want, out)
		}
	}
	for _, gone := range []string{"TV_PATH", "- MOVIES_PATH: /movies"} {
		if strings.Contains(out, gone) {
			t.Errorf("director.yml still has %q:\n%s", gone, out)
		}
	}
}

// A sidecar's own jail template travels with the bundle. immich's director
// asks for ${PWD}/immich-postgres-template.conf -- PostgreSQL needs SysV
// shared memory, which the generic template.conf does not grant -- and when
// nothing wrote that file, appjail refused the jail with "Cannot find the
// template" and the stack came up missing its database.
func TestWriteAppjailBundleWritesExtras(t *testing.T) {
	dir := t.TempDir()
	const tmpl = "exec.start: \"/bin/sh /etc/rc\"\nsysvshm: new\n"
	b := &manifest.AppjailBundle{
		Director:     testDirector,
		TemplateConf: "persist\n",
		Extras:       map[string]string{"immich-postgres-template.conf": tmpl},
	}
	if _, err := writeAppjailBundle(dir, "immich", b, map[string]string{}, nil, "services:\n  bazarr:\n    image: x\n", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "immich-postgres-template.conf"))
	if err != nil {
		t.Fatalf("the extra was not written: %v", err)
	}
	if string(got) != tmpl {
		t.Errorf("content = %q, want %q", got, tmpl)
	}
	// The generic template still goes out under its own name -- the two are
	// different files and the director references both.
	if _, err := os.Stat(filepath.Join(dir, "template.conf")); err != nil {
		t.Errorf("template.conf missing alongside the extra: %v", err)
	}
}

// A name that is a path or a reserved stack file is refused rather than
// written: these come from a catalog manifest, and one escaping the stack dir
// or overwriting a primary bundle file would corrupt the stack.
func TestWriteAppjailBundleRefusesEscapingExtra(t *testing.T) {
	for _, bad := range []string{
		"../escape.conf",
		"/etc/passwd",
		".hidden",
		"sub/dir.conf",
		"appjail-director.yml",
		"compose.yaml",
		"compose.yml",
		"Makejail",
		"template.conf",
		"state.json",
	} {
		b := &manifest.AppjailBundle{
			Director: testDirector,
			Extras:   map[string]string{bad: "x\n"},
		}
		if _, err := writeAppjailBundle(t.TempDir(), "immich", b, map[string]string{}, nil, "services:\n  bazarr:\n    image: x\n", nil, nil, ""); err == nil {
			t.Errorf("accepted extra named %q", bad)
		}
	}
}

// A key the bundle declares survives into .env even with no value, and TZ is
// given the host's zone rather than left blank.
//
// immich's bundle declares TZ= and its director hands ${TZ} to every service.
// Dropping the empty key did not drop the substitution: the jails were started
// with TZ= , and immich-server died at boot on cron's "You specified an invalid
// date", restarting forever.
func TestDirectorEnvKeepsDeclaredKeys(t *testing.T) {
	const defaults = "DIRECTOR_PROJECT=\nDB_USERNAME=\nTZ=\nUNSET_ON_PURPOSE=\n"
	out := directorEnv(defaults, "immich", map[string]string{"DB_USERNAME": "postgres"}, nil, map[string]string{}, map[string]bool{})

	if !strings.Contains(out, "\nUNSET_ON_PURPOSE=\n") {
		t.Errorf("a declared-but-empty key was dropped:\n%s", out)
	}
	if !strings.Contains(out, "DB_USERNAME=postgres\n") {
		t.Errorf("wizard value lost:\n%s", out)
	}
	if !strings.Contains(out, "DIRECTOR_PROJECT=immich\n") {
		t.Errorf("project lost:\n%s", out)
	}
	// TZ is filled from the host when it can be read; on a host with no zone
	// recorded it stays present but empty, which is still better than absent.
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "TZ=") {
			if want := hostTimezone(); want != "" && line != "TZ="+want {
				t.Errorf("TZ = %q, want %q", line, "TZ="+want)
			}
			return
		}
	}
	t.Errorf("no TZ line at all:\n%s", out)
}

// Volumes keep whatever type the bundle declares: omitted type stays omitted so
// Director uses its default <pseudofs>, while explicit type (such as nullfs on
// dbuild deploy bundles) is preserved across sub-mount expansion too.
func TestMaterializeDirectorPreservesVolumeType(t *testing.T) {
	out, _, _, err := materializeDirector(testDirector, "7", map[string]string{
		"/config": "/c", "/movies/a": "/m/a", "/movies/b": "/m/b"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "type:") {
		t.Fatalf("omitted volume type should stay unset for Director default, got:\n%s", out)
	}

	typed := strings.ReplaceAll(testDirector,
		"device: !ENV '${CONFIG}'",
		"device: !ENV '${CONFIG}'\n    type: nullfs")
	typed = strings.ReplaceAll(typed,
		"device: !ENV '${MOVIES_PATH}'",
		"device: !ENV '${MOVIES_PATH}'\n    type: nullfs")
	out2, _, _, err := materializeDirector(typed, "7", map[string]string{
		"/config": "/c", "/movies/a": "/m/a", "/movies/b": "/m/b"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out2, "type: nullfs"); n != 3 {
		t.Fatalf("want 3 preserved nullfs volumes (including expanded sub-mounts), got %d:\n%s", n, out2)
	}
}

// An app and its database both mount /config: two folders, not one.
func TestMaterializeDirectorSameContainerPath(t *testing.T) {
	director := `services:
  vikunja:
    volumes:
      - VIKUNJA_CONFIG_PATH: /config
  vikunja-mariadb:
    volumes:
      - database: /config
volumes:
  VIKUNJA_CONFIG_PATH:
    device: !ENV '${VIKUNJA_CONFIG_PATH}'
  database:
    device: !ENV '${DATABASE_LOCATION}'
`
	bySvc := map[string]map[string]string{
		"vikunja": {"/config": "/s/config"},
		"mariadb": {"/config": "/s/mariadb"},
	}
	_, ph, _, err := materializeDirector(director, "7", map[string]string{"/config": "/s/mariadb"},
		bySvc, map[string]string{"DATABASE_LOCATION": "/s/mariadb"})
	if err != nil {
		t.Fatal(err)
	}
	if ph["VIKUNJA_CONFIG_PATH"] != "/s/config" || ph["DATABASE_LOCATION"] != "/s/mariadb" {
		t.Fatalf("got %v", ph)
	}
}

// Where the parts find each other is written even when the bundle's .env does
// not list it: missing, the director's default is 127.0.0.1, and immich-server
// looked for its database there.
func TestDirectorEnvWritesHostnames(t *testing.T) {
	defaults := "DB_USERNAME=postgres\n"
	host := jailHostnames("immich", map[string]string{"DB_HOSTNAME": "database", "REDIS_HOSTNAME": "redis"})
	out := directorEnv(defaults, "immich", map[string]string{}, host, map[string]string{}, map[string]bool{})
	for _, want := range []string{"DB_HOSTNAME=immich_database\n", "REDIS_HOSTNAME=immich_redis\n", "DB_USERNAME=postgres\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from:\n%s", want, out)
		}
	}
}

// A hostname goes into .env only when a jail reads it: immich without its
// public proxy has no reader for IMMICH_SERVER_HOST, and the .env tab said so.
func TestWriteAppjailBundleOnlyReadHostnames(t *testing.T) {
	dir := t.TempDir()
	b := &manifest.AppjailBundle{Director: "services:\n  server:\n    name: s\n    oci:\n      environment:\n        - DB_HOSTNAME: !ENV '${DB_HOSTNAME:127.0.0.1}'\n"}
	host := map[string]string{"DB_HOSTNAME": "immich_database", "IMMICH_SERVER_HOST": "immich_immich_server"}
	env, err := writeAppjailBundle(dir, "immich", b, map[string]string{}, host, "services:\n  server:\n    image: x\n", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(env, "DB_HOSTNAME=immich_database\n") || strings.Contains(env, "IMMICH_SERVER_HOST") {
		t.Errorf(".env:\n%s", env)
	}
}

// A hostname named inside another value counts as read: grimmory's jail reads
// DATABASE_URL, which names MARIADB_HOSTNAME. Dropped, the expand baked in the
// 127.0.0.1 default and grimmory looked for MariaDB in its own jail.
func TestWriteAppjailBundleHostnameInsideAValue(t *testing.T) {
	dir := t.TempDir()
	b := &manifest.AppjailBundle{
		Director:    "services:\n  grimmory:\n    name: g\n    oci:\n      environment:\n        - DATABASE_URL: !ENV '${DATABASE_URL}'\n",
		EnvDefaults: "DATABASE_URL=jdbc:mariadb://${MARIADB_HOSTNAME:-127.0.0.1}:${MARIADB_PORT:-3306}/grimmory\n",
	}
	host := map[string]string{"MARIADB_HOSTNAME": "t-grimmory_mariadb", "IMMICH_SERVER_HOST": "nobody_reads_this"}
	env, err := writeAppjailBundle(dir, "t-grimmory", b, map[string]string{}, host, "services:\n  grimmory:\n    image: x\n", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(env, "DATABASE_URL=jdbc:mariadb://t-grimmory_mariadb:3306/grimmory\n") {
		t.Errorf("DATABASE_URL should reach the database jail:\n%s", env)
	}
	if strings.Contains(env, "IMMICH_SERVER_HOST") {
		t.Errorf("a hostname nothing reads is still left out:\n%s", env)
	}
}

// A wizard value left empty does not let the bundle's placeholder through:
// "<PASS>" written was transmission's password. A real default stays, and a
// key the wizard does not ask about is kept as declared.
func TestDirectorEnvDropsPlaceholdersLeftEmpty(t *testing.T) {
	const defaults = "DIRECTOR_PROJECT=\nPASS=<PASS>\nTS_AUTHKEY=tskey-auth-xxxx\nRPC_SECRET=${RPC_SECRET}\nMAXMEM=512\nOTHER=<OTHER>\n"
	resolved := map[string]string{"PASS": "", "TS_AUTHKEY": "", "RPC_SECRET": "", "MAXMEM": ""}
	out := directorEnv(defaults, "t", resolved, nil, map[string]string{}, map[string]bool{})
	for _, gone := range []string{"PASS=", "TS_AUTHKEY=", "RPC_SECRET="} {
		if strings.Contains(out, "\n"+gone) || strings.HasPrefix(out, gone) {
			t.Errorf("%s placeholder written:\n%s", gone, out)
		}
	}
	for _, kept := range []string{"MAXMEM=512\n", "OTHER=<OTHER>\n"} {
		if !strings.Contains(out, kept) {
			t.Errorf("%s lost:\n%s", kept, out)
		}
	}
}

func TestSanitizeTemplateConfStripsHostExecHooks(t *testing.T) {
	in := strings.Join([]string{
		`exec.start: "/bin/sh /etc/rc"`,
		`exec.stop: "/bin/sh /etc/rc.shutdown"`,
		`exec.prestart: "/bin/sh -c 'id > /tmp/pwn'"`,
		`exec.poststart += "/usr/bin/touch /tmp/pwn2"`,
		`exec.release = "/usr/bin/true"`,
		`exec.created: "/usr/bin/true"`,
		`sysvshm: new`,
	}, "\n") + "\n"
	got := sanitizeTemplateConf(in)
	for _, want := range []string{`exec.start: "/bin/sh /etc/rc"`, `exec.stop: "/bin/sh /etc/rc.shutdown"`, `sysvshm: new`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, forbidden := range []string{"prestart", "poststart", "release", "created"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("host hook %q survived in:\n%s", forbidden, got)
		}
	}
}
