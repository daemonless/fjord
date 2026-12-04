package appjail

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"gopkg.in/yaml.v3"
)

// Fixture: uptime-kuma on saturn, made by a director project outside fjord.
func TestConvertJail(t *testing.T) {
	info := jailInfo{
		Name: "uptime_kuma_uptime_kuma", Image: "ghcr.io/daemonless/uptime-kuma:latest", State: "running",
		Network: "ajnet", Address: "10.0.0.3", NAT: true,
		Exposes: []exposeEntry{{"3001", "3001", "tcp"}},
		Mounts:  []mountEntry{{"/containers/uptime-kuma/config", "/config", "<pseudofs>", "rw"}},
		Env:     map[string]string{"PUID": "1000", "PGID": "1000", "TZ": "UTC", "DATA_DIR": "/config"},
		User:    "root",
		Params: []string{
			`exec.start: "/bin/sh /etc/rc"`, `exec.stop: "/bin/sh /etc/rc.shutdown jail"`, "mount.devfs", "persist", "allow.raw_sockets",
			"vnet", `vnet.interface: "eb_1568ea0a609"`,
			`exec.prestart: "appjail network plug -e \"1568ea0a609\" -n \"ajnet\""`,
			`exec.poststart: "appjail network assign -d -e \"1568ea0a609\" -j \"${name}\" -n \"ajnet\""`,
			`exec.poststop: "appjail network unplug \"ajnet\" \"1568ea0a609\""`,
			`exec.prestart+: "appjail nat on jail \"${name}\""`, `exec.poststop+: "appjail nat off jail \"${name}\""`,
			`exec.prestart+: "appjail expose on \"${name}\""`, `exec.poststop+: "appjail expose off \"${name}\""`,
		},
	}
	spec := convertJail(info)
	if spec.Service != "uptime-kuma" {
		t.Errorf("service = %q", spec.Service)
	}
	for _, want := range []string{
		"  - virtualnet: 'ajnet:<random> default address:10.0.0.3'\n", "  - nat:\n",
		"    name: uptime_kuma_uptime_kuma\n", "      - expose: '3001:3001 proto:tcp'\n",
		"      user: root\n", "        - PUID: !ENV '${PUID}'\n", "        - DATA_DIR: '/config'\n",
		"      - UPTIME_KUMA_CONFIG_PATH: /config\n", "    device: !ENV '${UPTIME_KUMA_CONFIG_PATH}'\n",
	} {
		if !strings.Contains(spec.Director, want) {
			t.Errorf("director missing %q:\n%s", want, spec.Director)
		}
	}
	if !strings.Contains(spec.Makejail, "OPTION from=ghcr.io/daemonless/uptime-kuma:${tag}\n") || !strings.Contains(spec.Makejail, "ARG tag=latest\n") {
		t.Errorf("makejail:\n%s", spec.Makejail)
	}
	want := "# template.conf\n\nexec.start: \"/bin/sh /etc/rc\"\nexec.stop: \"/bin/sh /etc/rc.shutdown jail\"\nmount.devfs\npersist\nallow.raw_sockets\n"
	if spec.Template != want {
		t.Errorf("template kept plumbing:\n%s", spec.Template)
	}
	for _, want := range []string{"container_name: uptime_kuma_uptime_kuma\n", "      - \"${UPTIME_KUMA_CONFIG_PATH}:/config\"\n", "      - \"3001:3001\"\n", "      - PUID=${PUID}\n"} {
		if !strings.Contains(spec.Compose, want) {
			t.Errorf("compose missing %q:\n%s", want, spec.Compose)
		}
	}
	if spec.Env != "PGID=1000\nPUID=1000\nTZ=UTC\nUPTIME_KUMA_CONFIG_PATH=/containers/uptime-kuma/config\n" {
		t.Errorf("env:\n%s", spec.Env)
	}
	if len(spec.Notes) != 0 {
		t.Errorf("notes: %v", spec.Notes)
	}
}

// A jail whose image has no dhclient cannot request a lease, and saying the
// DHCP server did not answer sends someone to the wrong machine.
func TestMissingDHClient(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mk := func(jail string, withDHClient bool) {
		rcd := filepath.Join(root, jail, "jail", "etc", "rc.d")
		if err := os.MkdirAll(rcd, 0o755); err != nil {
			t.Fatal(err)
		}
		if withDHClient {
			if err := os.WriteFile(filepath.Join(rcd, "dhclient"), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("has", true)
	mk("lacks", false)

	old := jailsDirOverride
	jailsDirOverride = root
	t.Cleanup(func() { jailsDirOverride = old })

	if missingDHClient(ctx, "has") {
		t.Error("reported dhclient missing when it is there")
	}
	if !missingDHClient(ctx, "lacks") {
		t.Error("did not notice the image has no dhclient")
	}
	// A jail that is not mounted must not look like every image lacks it.
	if missingDHClient(ctx, "nosuchjail") {
		t.Error("answered for a jail whose filesystem is not there")
	}
}

// `appjail oci get-args` answers with each argument double-quoted, as stored
// in conf/boot/oci/args. Adopting some-redis quoted those words again, so the
// jail ran a program literally named "redis-server" (quotes included) and
// nothing started; "very verbose" would have become two arguments.
func TestConvertJailKeepsArguments(t *testing.T) {
	info := jailInfo{
		Name: "some-redis", Image: "ghcr.io/appjail-makejails/redis:latest", State: "running",
		Args:       `"redis-server" "--protected-mode" "no" "--loglevel" "very verbose" "it's" "say \"hi\""`,
		Entrypoint: `"/usr/local/bin/docker-entrypoint.sh"`,
	}
	spec := convertJail(info)
	for _, want := range []string{
		`      arguments: ['redis-server', '--protected-mode', 'no', '--loglevel', 'very verbose', 'it''s', 'say "hi"']` + "\n",
		`      entrypoint: ['/usr/local/bin/docker-entrypoint.sh']` + "\n",
	} {
		if !strings.Contains(spec.Director, want) {
			t.Errorf("director missing %q:\n%s", want, spec.Director)
		}
	}
}

func TestOCIWords(t *testing.T) {
	for in, want := range map[string][]string{
		`"serve"`:                 {"serve"},
		`"a b" "c"`:               {"a b", "c"},
		`"back\\slash" "q\"uote"`: {`back\slash`, `q"uote`},
		`plain words`:             {"plain", "words"}, // not quoted: split on spaces
		``:                        nil,
		`  "x"  `:                 {"x"},
	} {
		if got := ociWords(in); strings.Join(got, "|") != strings.Join(want, "|") || len(got) != len(want) {
			t.Errorf("ociWords(%q) = %q, want %q", in, got, want)
		}
	}
}

// YAML-special literal env values survive; references stay bare.
func TestConvertJailQuotesLiteralEnv(t *testing.T) {
	info := jailInfo{
		Name: "app", Image: "ghcr.io/x/app:latest", State: "running",
		Env: map[string]string{"GREETING": "hi # there: friend", "PUID": "1000"},
	}
	spec := convertJail(info)
	svcs := composepkg.ParseServices(spec.Compose, map[string]string{"PUID": "1000"})
	if len(svcs) != 1 || svcs[0].Env["GREETING"] != "hi # there: friend" {
		t.Fatalf("literal value lost: %+v\n%s", svcs, spec.Compose)
	}
	if !strings.Contains(spec.Compose, "      - PUID=${PUID}\n") {
		t.Errorf("reference was quoted:\n%s", spec.Compose)
	}
}

// What `jail get -Ipt <jail> networks network_ip4` prints (appjail 5.7.0 on
// netlab). The header is what -H used to add: read as data, it became a
// virtualnet on "NETWORKS" at "NETWORK_IP4".
func TestJailNetwork(t *testing.T) {
	for _, c := range []struct{ out, network, address string }{
		{"ajnet 10.0.0.3", "ajnet", "10.0.0.3"},
		{"ajnet,other 10.0.0.3,10.1.0.2", "ajnet", "10.0.0.3"},
		{"ajnet -", "ajnet", ""},
		{"", "", ""},
		{"- -", "", ""},
	} {
		if n, a := jailNetwork(c.out); n != c.network || a != c.address {
			t.Errorf("%q: got %q %q, want %q %q", c.out, n, a, c.network, c.address)
		}
	}
}

// Env literals must reach the jail as the same STRING. Unquoted, YAML 1.1 (PyYAML, which
// appjail-director uses) types them: true -> bool -> "True", 1.10 -> 1.1, 0755 -> 493.
func TestConvertJailQuotesTypedLookingEnv(t *testing.T) {
	vals := map[string]string{
		"A_BOOL": "true", "B_YES": "yes", "C_OFF": "off", "D_NULL": "~",
		"E_FLOAT": "1.10", "F_OCTAL": "0755", "G_INT": "1000", "H_QUOTE": "it's",
	}
	spec := convertJail(jailInfo{Name: "app", Image: "ghcr.io/x/app:latest", State: "running", Env: vals})
	for k, v := range vals {
		want := "        - " + k + ": '" + strings.ReplaceAll(v, "'", "''") + "'\n"
		if !strings.Contains(spec.Director, want) {
			t.Errorf("%s not emitted as a quoted string; want %q in:\n%s", k, want, spec.Director)
		}
	}
}

// Line breaks and control characters cannot live in a single-quoted scalar; they must
// round-trip too. Checked by loading the generated YAML, not by substring.
func TestConvertJailEnvRoundTripsAwkwardValues(t *testing.T) {
	vals := map[string]string{"NL": "a\nb", "CRLF": "x\r\ny", "ESC": "\x1b[0m", "Q": `it's "q"`, "TAB": "a\tb"}
	spec := convertJail(jailInfo{Name: "app", Image: "ghcr.io/x/app:latest", State: "running", Env: vals})
	var doc struct {
		Services map[string]struct {
			OCI struct {
				Environment []map[string]string `yaml:"environment"`
			} `yaml:"oci"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(spec.Director), &doc); err != nil {
		t.Fatalf("director does not parse: %v\n%s", err, spec.Director)
	}
	got := map[string]string{}
	for _, svc := range doc.Services {
		for _, e := range svc.OCI.Environment {
			for k, v := range e {
				got[k] = v
			}
		}
	}
	for k, v := range vals {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}
}

type fakeExitError int

func (e fakeExitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e fakeExitError) ExitCode() int { return int(e) }

// Unset OCI user/workdir exit 66 (EX_NOINPUT) and disabled RACCT exits 69
// (EX_UNAVAILABLE); neither is an error when inspecting a jail for adoption.
func TestInspectJailAllowsUnsetOCIAndDisabledRACCT(t *testing.T) {
	old := execRuns
	t.Cleanup(func() { execRuns = old })

	// Real os/exec ExitError must match isExitCode too.
	if err := exec.Command("sh", "-c", "exit 66").Run(); !isExitCode(err, exNoInput) {
		t.Fatalf("isExitCode missed real exit 66: %v", err)
	}

	execRuns = &scriptedRunner{
		fn: func(name string, args ...string) ([]byte, error) {
			cmd := name + " " + strings.Join(args, " ")
			switch cmd {
			case "appjail jail get -Ipt -- web networks network_ip4":
				return []byte("ajnet 10.0.0.8\n"), nil
			case "appjail expose list -HIpt web hport jport protocol":
				return []byte("8080\t80\ttcp\n"), nil
			case "appjail fstab jail web list -HIpt device mountpoint type options":
				return []byte("/srv/web/html\t/usr/local/www\tnullfs\trw\n"), nil
			case "appjail oci ls-env web":
				return []byte("TZ\n"), nil
			case "appjail oci get-env web TZ":
				return []byte("UTC\n"), nil
			case "appjail oci get-user web":
				return nil, fakeExitError(exNoInput)
			case "appjail oci get-entrypoint web":
				return nil, nil
			case "appjail oci get-args web":
				return nil, nil
			case "appjail oci get-workdir web":
				return nil, fakeExitError(exNoInput)
			case "appjail-config getAll -j web":
				return []byte("persist\nexec.prestart+: \"appjail nat on jail \\\"${name}\\\"\"\n"), nil
			case "appjail limits list -HIpt web":
				return []byte("RACCT disabled\n"), fakeExitError(exUnavailable)
			case "appjail devfs list -HIpt web":
				return nil, nil
			default:
				t.Fatalf("unexpected command: %s", cmd)
				return nil, nil
			}
		},
	}

	info, err := inspectJail(context.Background(), "web")
	if err != nil {
		t.Fatalf("inspectJail failed on exit 66/69: %v", err)
	}
	if info.User != "" || info.Workdir != "" || info.HasLimits {
		t.Fatalf("got User=%q Workdir=%q HasLimits=%v, want empty/false", info.User, info.Workdir, info.HasLimits)
	}
	if info.Network != "ajnet" || info.Address != "10.0.0.8" || !info.NAT {
		t.Fatalf("network/nat = %+v", info)
	}
	if len(info.Exposes) != 1 || info.Exposes[0] != (exposeEntry{"8080", "80", "tcp"}) {
		t.Fatalf("exposes = %+v", info.Exposes)
	}
	if info.Env["TZ"] != "UTC" {
		t.Fatalf("env = %+v", info.Env)
	}

	// Unexpected exit codes still fail inspection.
	execRuns = &scriptedRunner{
		fn: func(name string, args ...string) ([]byte, error) {
			cmd := name + " " + strings.Join(args, " ")
			if cmd == "appjail oci get-user web" {
				return nil, fakeExitError(65)
			}
			if cmd == "appjail jail get -Ipt -- web networks network_ip4" {
				return []byte("ajnet 10.0.0.8\n"), nil
			}
			return nil, nil
		},
	}
	if _, err := inspectJail(context.Background(), "web"); err == nil {
		t.Fatal("expected error when get-user exits 65")
	}
}
