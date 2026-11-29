package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
)

// immich's shape: four services, one of which needs a jail template for
// PostgreSQL's SysV shared memory -- and that template carries the ip4/ip6
// inherit lines that put a host-networked jail on the host's stack.
const templateDirector = `options:
  - alias:
  - ip4_inherit:
services:
  immich-server:
    name: immich_immich_server
    options:
      - from: ghcr.io/daemonless/immich-server:latest
  redis:
    name: immich_redis
    options:
      - from: ghcr.io/daemonless/redis:latest
  database:
    name: immich_database
    options:
      - from: ghcr.io/daemonless/immich-postgres:latest
      - template: !ENV '${PWD}/immich-postgres-template.conf'
`

const postgresTemplate = `# The jail PostgreSQL runs in.

exec.start: "/bin/sh /etc/rc"
sysvmsg: new
sysvsem: new
sysvshm: new
mount.devfs
persist
ip4: inherit
ip6: inherit
`

func TestStripJailAddressing(t *testing.T) {
	out := stripJailAddressing(postgresTemplate)
	// The reason the template exists survives.
	for _, keep := range []string{"sysvmsg: new", "sysvsem: new", "sysvshm: new", "mount.devfs", "persist", "exec.start"} {
		if !strings.Contains(out, keep) {
			t.Errorf("lost %q:\n%s", keep, out)
		}
	}
	// What jail(8) refuses next to vnet does not.
	for _, gone := range []string{"ip4", "ip6"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q survived:\n%s", gone, out)
		}
	}
}

// The ip4.addr/ip6.addr family is refused by jail(8) for the same reason and
// is the spelling someone else's template is likelier to use.
func TestStripJailAddressingParamFamily(t *testing.T) {
	in := "ip4.addr = 192.168.4.9;\nip6.addr: ::1\nip4\nallow.raw_sockets\nvip4_thing: keep\n"
	out := stripJailAddressing(in)
	for _, gone := range []string{"ip4.addr", "ip6.addr", "192.168.4.9"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q survived:\n%s", gone, out)
		}
	}
	if strings.Contains(out, "\nip4\n") {
		t.Errorf("bare ip4 survived:\n%s", out)
	}
	// A parameter that merely starts with the same letters is not one of them.
	for _, keep := range []string{"allow.raw_sockets", "vip4_thing: keep"} {
		if !strings.Contains(out, keep) {
			t.Errorf("lost %q:\n%s", keep, out)
		}
	}
}

func TestNetTemplateName(t *testing.T) {
	for in, want := range map[string]string{
		"immich-postgres-template.conf": "immich-postgres-template.net.conf",
		"template.conf":                 "template.net.conf",
		"plain":                         "plain.net",
		"template.net.conf":             "template.net.conf", // already there
	} {
		if got := netTemplateName(in); got != want {
			t.Errorf("netTemplateName(%q) = %q, want %q", in, got, want)
		}
		if got := baseTemplateName(netTemplateName(in)); got != baseTemplateName(in) {
			t.Errorf("baseTemplateName round trip for %q: %q", in, got)
		}
	}
}

// Attaching rewrites the reference and nothing else about it: the !ENV tag and
// the ${PWD} are how appjail finds the file at all, and losing either breaks
// every stack with a template, attached or not.
func TestSetDirectorNetworksRetargetsTemplate(t *testing.T) {
	seedNetwork(t)
	out, err := setDirectorNetworks(context.Background(), templateDirector, "immich",
		[]composepkg.Attachment{{Network: "vlan6"}})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	want := "- template: !ENV '${PWD}/immich-postgres-template.net.conf'"
	if !strings.Contains(out, want) {
		t.Fatalf("missing %q in:\n%s", want, out)
	}
	back, err := clearDirectorNetworks(out)
	if err != nil {
		t.Fatalf("clearDirectorNetworks: %v", err)
	}
	// Detach goes back to AppJail's default virtualnet (still VNET), so the
	// .net template variant stays selected.
	if !strings.Contains(back, want) {
		t.Errorf("detach did not keep the .net template for default virtualnet:\n%s", back)
	}
}

func TestRetargetVnetTemplatesDefaultVirtualnet(t *testing.T) {
	const vnetDirector = `options:
  - virtualnet: ':<random> default'
  - nat:
services:
  gitea:
    name: gitea_gitea
    options:
      - container: 'args:--pull'
  postgres:
    name: gitea_postgres
    options:
      - from: ghcr.io/daemonless/postgres:17
      - template: !ENV '${PWD}/postgres-template.conf'
  abs:
    name: gitea_abs
    options:
      - template: '/etc/custom.conf'
`
	out, err := retargetVnetTemplates(vnetDirector)
	if err != nil {
		t.Fatalf("retargetVnetTemplates: %v", err)
	}
	if !strings.Contains(out, "- template: !ENV '${PWD}/postgres-template.net.conf'") {
		t.Errorf("virtualnet service did not retarget to .net.conf:\n%s", out)
	}
	if !strings.Contains(out, "- template: '/etc/custom.conf'") && !strings.Contains(out, "- template: /etc/custom.conf") {
		t.Errorf("absolute host template should remain untouched:\n%s", out)
	}

	hostOut, err := retargetVnetTemplates(templateDirector)
	if err != nil {
		t.Fatalf("retargetVnetTemplates(host): %v", err)
	}
	if strings.Contains(hostOut, ".net.conf") {
		t.Errorf("host-networked director must not retarget to .net.conf:\n%s", hostOut)
	}
}

func TestWriteAppjailBundleVirtualnetPostgresTemplate(t *testing.T) {
	dir := t.TempDir()
	const giteaDirector = `options:
  - virtualnet: ':<random> default'
  - nat:
services:
  gitea:
    name: gitea_gitea
    options:
      - container: 'args:--pull'
  postgres:
    name: gitea_postgres
    options:
      - from: ghcr.io/daemonless/postgres:17
      - template: !ENV '${PWD}/postgres-template.conf'
`
	b := &manifest.AppjailBundle{
		Director: giteaDirector,
		Extras: map[string]string{
			"postgres-template.conf": postgresTemplate,
		},
	}
	compose := "services:\n  gitea:\n    image: ghcr.io/daemonless/gitea:latest\n  postgres:\n    image: ghcr.io/daemonless/postgres:17\n"
	if _, err := writeAppjailBundle(dir, "sr2-aj-gitea", b, map[string]string{}, nil, compose, nil, nil, ""); err != nil {
		t.Fatalf("writeAppjailBundle: %v", err)
	}
	dirBytes, err := os.ReadFile(filepath.Join(dir, "appjail-director.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dirBytes), "postgres-template.net.conf") {
		t.Errorf("appjail-director.yml did not retarget postgres-template to .net.conf:\n%s", dirBytes)
	}
	netTpl, err := os.ReadFile(filepath.Join(dir, "postgres-template.net.conf"))
	if err != nil {
		t.Fatalf("postgres-template.net.conf not written: %v", err)
	}
	if !strings.Contains(string(netTpl), "sysvshm: new") {
		t.Errorf("postgres-template.net.conf lost sysvshm:\n%s", netTpl)
	}
	for _, gone := range []string{"ip4: inherit", "ip6: inherit"} {
		if strings.Contains(string(netTpl), gone) {
			t.Errorf("%q survived in postgres-template.net.conf:\n%s", gone, netTpl)
		}
	}
}

func TestRetargetVnetTemplatesProjectTemplateAfterSetDirectorModes(t *testing.T) {
	const projTmpl = `options:
  - virtualnet: ':<random> default'
  - nat:
  - template: !ENV '${PWD}/tpl.conf'
services:
  web:
    name: app_web
    options:
      - container: 'args:--pull'
  db:
    name: app_db
    options:
      - from: ghcr.io/daemonless/postgres:17
`
	moded, err := setDirectorModes(projTmpl, map[string]string{"web": "host"})
	if err != nil {
		t.Fatalf("setDirectorModes: %v", err)
	}
	out, err := retargetVnetTemplates(moded)
	if err != nil {
		t.Fatalf("retargetVnetTemplates: %v", err)
	}
	webSec := strings.SplitN(strings.SplitN(out, "  db:", 2)[0], "  web:", 2)[1]
	dbSec := strings.SplitN(out, "  db:", 2)[1]
	if strings.Contains(webSec, ".net.conf") || !strings.Contains(webSec, "${PWD}/tpl.conf") {
		t.Errorf("host service should keep base template:\n%s", out)
	}
	if !strings.Contains(dbSec, "${PWD}/tpl.net.conf") {
		t.Errorf("VNET service missing retargeted project template:\n%s", out)
	}
	again, err := retargetVnetTemplates(out)
	if err != nil || again != out {
		t.Errorf("second retargetVnetTemplates not byte-identical: err=%v diff=%v", err, again != out)
	}

	// All-VNET services with a project-level template retarget in place without
	// pushing the template into every service.
	allVnetOut, err := retargetVnetTemplates(projTmpl)
	if err != nil {
		t.Fatalf("retargetVnetTemplates(allVnet): %v", err)
	}
	head := strings.SplitN(allVnetOut, "services:", 2)[0]
	if !strings.Contains(head, "${PWD}/tpl.net.conf") {
		t.Errorf("all-VNET project template should retarget in place:\n%s", allVnetOut)
	}

	// Second save switching one service from an already-.net project template
	// back to host restores base template for that service and keeps .net on db.
	mixedSecond, err := setDirectorModes(allVnetOut, map[string]string{"web": "host"})
	if err != nil {
		t.Fatalf("setDirectorModes(mixedSecond): %v", err)
	}
	mixedSecondOut, err := retargetVnetTemplates(mixedSecond)
	if err != nil {
		t.Fatalf("retargetVnetTemplates(mixedSecond): %v", err)
	}
	web2 := strings.SplitN(strings.SplitN(mixedSecondOut, "  db:", 2)[0], "  web:", 2)[1]
	db2 := strings.SplitN(mixedSecondOut, "  db:", 2)[1]
	if strings.Contains(web2, ".net.conf") || !strings.Contains(web2, "${PWD}/tpl.conf") {
		t.Errorf("second-save host service kept .net.conf:\n%s", mixedSecondOut)
	}
	if !strings.Contains(db2, "${PWD}/tpl.net.conf") {
		t.Errorf("second-save VNET service lost .net.conf:\n%s", mixedSecondOut)
	}

	// Second save switching all services from an already-.net project template
	// back to host restores the project template to base.
	hostModes, err := allHost(allVnetOut)
	if err != nil {
		t.Fatalf("allHost: %v", err)
	}
	allHostModed, err := setDirectorModes(allVnetOut, hostModes)
	if err != nil {
		t.Fatalf("setDirectorModes(allHost): %v", err)
	}
	allHostOut, err := retargetVnetTemplates(allHostModed)
	if err != nil {
		t.Fatalf("retargetVnetTemplates(allHost): %v", err)
	}
	if strings.Contains(allHostOut, ".net.conf") || !strings.Contains(allHostOut, "${PWD}/tpl.conf") {
		t.Errorf("all-host second save should restore base project template:\n%s", allHostOut)
	}

	// Stack-wide disableDirectorNetworks puts templates on .net, and a
	// subsequent retargetVnetTemplates keeps them on .net.
	disabled, err := disableDirectorNetworks(templateDirector)
	if err != nil {
		t.Fatalf("disableDirectorNetworks: %v", err)
	}
	if !strings.Contains(disabled, "immich-postgres-template.net.conf") {
		t.Errorf("disableDirectorNetworks should use .net template:\n%s", disabled)
	}
	disabledAfter, err := retargetVnetTemplates(disabled)
	if err != nil || !strings.Contains(disabledAfter, "immich-postgres-template.net.conf") {
		t.Errorf("retargetVnetTemplates should preserve none-mode .net template: err=%v\n%s", err, disabledAfter)
	}

	// Non-VNET service options (nat/macaddr) must not mask project virtualnet,
	// reset_options: yes opts out of project VNET and project template pushdown,
	// and non-local template paths stay untouched.
	const edgeCases = `options:
  - virtualnet: ':<random> default'
  - template: !ENV '${PWD}/base.conf'
services:
  natonly:
    name: app_natonly
    options:
      - nat:
      - macaddr: 'sb_x:02:00:00:00:00:01'
  reset:
    name: app_reset
    reset_options: yes
    options:
      - template: !ENV '${PWD}/reset.conf'
  nonlocal:
    name: app_nonlocal
    options:
      - template: 'conf/pg.conf'
      - template: !ENV '${OTHER_DIR}/x.conf'
`
	edgeOut, err := retargetVnetTemplates(edgeCases)
	if err != nil {
		t.Fatalf("retargetVnetTemplates(edge): %v", err)
	}
	if !strings.Contains(edgeOut, "${PWD}/base.net.conf") {
		t.Errorf("natonly service should remain VNET and get base.net.conf:\n%s", edgeOut)
	}
	if strings.Contains(edgeOut, "reset.net.conf") {
		t.Errorf("reset_options: yes service must not retarget:\n%s", edgeOut)
	}
	for _, keep := range []string{"conf/pg.conf", "${OTHER_DIR}/x.conf"} {
		if !strings.Contains(edgeOut, keep) {
			t.Errorf("non-local template %q changed:\n%s", keep, edgeOut)
		}
	}
}

func TestStackSaveRetargetsPreFixVirtualnetDirector(t *testing.T) {
	s := &server{
		manager:  stack.NewManager(t.TempDir()),
		backends: map[string]engine.Backend{"appjail": engine.Unavailable("appjail")},
	}
	preFixDirector := `options:
  - virtualnet: ':<random> default'
  - nat:
services:
  gitea:
    name: gitea_gitea
  postgres:
    name: gitea_postgres
    options:
      - from: ghcr.io/daemonless/postgres:17
      - template: !ENV '${PWD}/postgres-template.conf'
`
	compose := "services:\n  gitea:\n    image: ghcr.io/daemonless/gitea:latest\n  postgres:\n    image: ghcr.io/daemonless/postgres:17\n"
	if err := s.manager.Save(&stack.Stack{Name: "app", Compose: compose, Director: preFixDirector}); err != nil {
		t.Fatal(err)
	}
	cur, err := s.manager.Get("app")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cur.Dir, "postgres-template.conf"), []byte(postgresTemplate), 0o644); err != nil {
		t.Fatal(err)
	}

	reqBody := `{"compose":"services:\n  gitea:\n    image: ghcr.io/daemonless/gitea:latest\n  postgres:\n    image: ghcr.io/daemonless/postgres:17\n","env":""}`
	rec := httptest.NewRecorder()
	s.stackSave(rec, httptest.NewRequest(http.MethodPost, "/api/stacks/app/save", strings.NewReader(reqBody)), "app")
	if rec.Code != http.StatusOK {
		t.Fatalf("stackSave: %d %s", rec.Code, rec.Body)
	}
	saved, err := s.manager.Get("app")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(saved.Director, "postgres-template.net.conf") {
		t.Errorf("stackSave did not retarget pre-fix director:\n%s", saved.Director)
	}
	netTpl, err := os.ReadFile(filepath.Join(saved.Dir, "postgres-template.net.conf"))
	if err != nil {
		t.Fatalf("postgres-template.net.conf not written: %v", err)
	}
	if strings.Contains(string(netTpl), "ip4: inherit") {
		t.Errorf("ip4: inherit survived:\n%s", netTpl)
	}
}

// Detaching has to take the per-service options off too. A project-level
// default cannot override an option a service still carries, so a stack taken
// off its network went on trying to attach to it.
func TestClearDirectorNetworksClearsServiceOptions(t *testing.T) {
	seedNetwork(t)
	attached, err := setDirectorNetworks(context.Background(), templateDirector, "immich",
		[]composepkg.Attachment{{Network: "vlan6"}})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	if !strings.Contains(attached, "bridge: 'epair:") {
		t.Fatalf("nothing to clear:\n%s", attached)
	}
	out, err := clearDirectorNetworks(attached)
	if err != nil {
		t.Fatalf("clearDirectorNetworks: %v", err)
	}
	for _, gone := range []string{"bridge: 'epair:", "ifconfig:", "dhcp:"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q survived the detach:\n%s", gone, out)
		}
	}
	if !strings.Contains(out, "virtualnet: ':<random> default'") {
		t.Errorf("did not go back to appjail's NAT network:\n%s", out)
	}
	// The bundle's own options are not fjord's to remove.
	for _, keep := range []string{"ghcr.io/daemonless/immich-postgres:latest", "immich_redis"} {
		if !strings.Contains(out, keep) {
			t.Errorf("lost %q:\n%s", keep, out)
		}
	}
}

func TestWriteNetTemplates(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "immich-postgres-template.conf"), []byte(postgresTemplate), 0o644); err != nil {
		t.Fatal(err)
	}
	// A bundle shipping its own .net.conf owns that name; generating over it
	// would replace a real template with a derived one.
	mine := filepath.Join(dir, "hand.net.conf")
	if err := os.WriteFile(mine, []byte("ip4: inherit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withHand := templateDirector + "  extra:\n    name: immich_extra\n    options:\n" +
		"      - template: !ENV '${PWD}/hand.net.conf'\n"
	if err := ensureNetTemplates(dir, withHand); err != nil {
		t.Fatalf("ensureNetTemplates: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "immich-postgres-template.net.conf"))
	if err != nil {
		t.Fatalf("variant not written: %v", err)
	}
	if !strings.Contains(string(got), "sysvshm: new") || strings.Contains(string(got), "ip4: inherit") {
		t.Errorf("variant is wrong:\n%s", got)
	}
	if !strings.HasPrefix(string(got), "# Generated by fjord") {
		t.Errorf("variant does not say it is generated:\n%s", got)
	}
	if b, _ := os.ReadFile(mine); string(b) != "ip4: inherit\n" {
		t.Errorf("overwrote a template the bundle ships: %q", b)
	}
	// The original is left alone: it is what host networking needs.
	if b, _ := os.ReadFile(filepath.Join(dir, "immich-postgres-template.conf")); !strings.Contains(string(b), "ip4: inherit") {
		t.Errorf("the base template lost its ip4 line:\n%s", b)
	}
	// A reference to a file no bundle shipped is appjail's to complain about.
	if err := ensureNetTemplates(dir, "services:\n  a:\n    options:\n      - template: !ENV '${PWD}/nope.conf'\n"); err != nil {
		t.Errorf("missing template should be ignored here: %v", err)
	}
}

// Attachments are written per service now, so reading only the project's
// options reported an attached stack as being on no network at all -- and the
// same network, once per jail, is still one network.
func TestDirectorAttachmentsPerService(t *testing.T) {
	seedNetwork(t)
	attached, err := setDirectorNetworks(context.Background(), templateDirector, "immich",
		[]composepkg.Attachment{{Network: "vlan6"}})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	atts := directorAttachments(attached)
	if len(atts) != 1 {
		t.Fatalf("got %d attachments, want 1: %+v", len(atts), atts)
	}
	if atts[0].Network != "vlan6" {
		t.Errorf("network = %q, want vlan6", atts[0].Network)
	}
}

// The shape stage 1 exists for: the service people use is on the LAN, its
// database and cache are on a segment only it can reach.
func TestSetDirectorNetworksPerServiceAttachments(t *testing.T) {
	seedNetwork(t)
	out, err := setDirectorNetworks(context.Background(), templateDirector, "immich",
		[]composepkg.Attachment{
			{Network: "vlan6", Service: "immich-server"},
			{Network: "vlan5", Service: "immich-server", IP: "192.168.5.10"},
			{Network: "vlan5", Service: "database", IP: "192.168.5.11"},
			{Network: "vlan5", Service: "redis", IP: "192.168.5.12"},
		})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	// Each service holds its own address. Before per-service attachments only
	// the first could, and the rest fell back to a lease or were refused.
	for _, want := range []string{
		"ifconfig: 'sb_immichimmi01:192.168.5.10/24'",
		"ifconfig: 'sb_immichdatab2:192.168.5.11/24'",
		"ifconfig: 'sb_immichredis1:192.168.5.12/24'",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// Only immich-server is on the second network.
	if n := strings.Count(out, "vlan6bridge"); n != 1 {
		t.Errorf("vlan6 attached to %d services, want 1:\n%s", n, out)
	}
	// The database is on a network, so it takes the template variant.
	if !strings.Contains(out, "immich-postgres-template.net.conf") {
		t.Errorf("database did not get the networked template:\n%s", out)
	}
}

// A service no attachment names keeps what it had. Stripping it would take the
// other three jails off their network on a payload that only mentioned one.
func TestSetDirectorNetworksLeavesUnnamedServicesAlone(t *testing.T) {
	seedNetwork(t)
	out, err := setDirectorNetworks(context.Background(), templateDirector, "immich",
		[]composepkg.Attachment{{Network: "vlan6", Service: "immich-server"}})
	if err != nil {
		t.Fatalf("setDirectorNetworks: %v", err)
	}
	if n := strings.Count(out, "bridge: 'epair:"); n != 1 {
		t.Errorf("expected exactly one service attached, got %d:\n%s", n, out)
	}
	// redis and database still carry only what the bundle gave them.
	for _, keep := range []string{"ghcr.io/daemonless/redis:latest", "ghcr.io/daemonless/immich-postgres:latest"} {
		if !strings.Contains(out, keep) {
			t.Errorf("lost %q:\n%s", keep, out)
		}
	}
	// And the one left on host networking keeps its host-stack template.
	if !strings.Contains(out, "immich-postgres-template.conf") ||
		strings.Contains(out, "immich-postgres-template.net.conf") {
		t.Errorf("an unattached service should keep the base template:\n%s", out)
	}
}

// A typo in a service name puts a jail on nothing and reads as the network
// being broken, which is a long way from the cause.
func TestSetDirectorNetworksRejectsUnknownService(t *testing.T) {
	seedNetwork(t)
	_, err := setDirectorNetworks(context.Background(), templateDirector, "immich",
		[]composepkg.Attachment{{Network: "vlan6", Service: "postgres"}})
	if err == nil {
		t.Fatal("accepted an attachment for a service the director does not have")
	}
	if !strings.Contains(err.Error(), "no service named") {
		t.Errorf("unhelpful error: %v", err)
	}
}
