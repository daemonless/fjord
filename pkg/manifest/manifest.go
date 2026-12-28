// Package manifest parses x-fjord catalog manifests (a compose file plus an
// x-fjord metadata block) and resolves a user's wizard input into the .env
// values and host directories needed to render a runnable stack.
package manifest

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Var is a wizard variable declared under x-fjord.variables.
type Var struct {
	Name     string
	Type     string // port | string | secret | path | zfs_dataset | image_tag | public_url | bool | int | choice | size
	Default  string
	Label    string
	Image    string // image repo for image_tag variables
	Optional bool
	Uid, Gid int    // host_permissions for zfs_dataset (0 -> default 1000)
	Mode     string // octal, e.g. "755"
	// Given marks a secret only its owner has (a tunnel token, a WireGuard
	// key): typed, never made up. Manifest `generate: false`.
	Given bool
	// Format chooses how fjord encodes a made-up secret (""/"hex", "base64", or "password").
	Format string `yaml:"format,omitempty" json:"format,omitempty"`
	// On and Off are the strings a "bool" variable writes when switched on
	// or off; default to "true" and "false".
	On, Off string
	// Min and Max bound an "int" variable when non-nil.
	Min, Max *int
	// Options are the allowed values for a "choice" variable.
	Options []VarOption
	// Level places the variable in the wizard: primary, options, or advanced.
	Level string
	// NeedsDomain: a public_url the app takes only as https:// and a domain
	// name (passkeys bind to one). Manifest `needs: domain`.
	NeedsDomain bool
	// BehindProxy is the value the variable takes when the app is served
	// through a reverse proxy (TRUST_PROXY=true). Manifest `behind_proxy`.
	BehindProxy *string
}

// VarOption is one selectable answer for a variable of type "choice".
// In YAML it may be a plain scalar ("debug") or a {value, label} mapping.
type VarOption struct {
	Value string `yaml:"value" json:"value"`
	Label string `yaml:"label,omitempty" json:"label,omitempty"`
}

// UnmarshalYAML decodes either a scalar option ("info") or a {value, label} map.
func (o *VarOption) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		o.Value = value.Value
		o.Label = value.Value
		return nil
	}
	var m struct {
		Value string `yaml:"value"`
		Label string `yaml:"label"`
	}
	if err := value.Decode(&m); err != nil {
		return err
	}
	o.Value = m.Value
	o.Label = m.Label
	if o.Label == "" {
		o.Label = m.Value
	}
	return nil
}

// IsBool reports whether the variable is a boolean toggle: either declared as
// type "bool", or an untyped/string variable whose default is "true" or "false".
func (v Var) IsBool() bool {
	if v.Type == "bool" {
		return true
	}
	if v.Type == "" || v.Type == "string" {
		return isTrueFalse(v.Default)
	}
	return false
}

// BoolValues returns the on and off strings for a boolean variable, defaulting
// to "true" and "false".
func (v Var) BoolValues() (on, off string) {
	on, off = v.On, v.Off
	if on == "" {
		on = "true"
	}
	if off == "" {
		off = "false"
	}
	return on, off
}

// HasOption reports whether val is one of a choice variable's allowed options.
func (v Var) HasOption(val string) bool {
	for _, o := range v.Options {
		if o.Value == val {
			return true
		}
	}
	return false
}

func (v Var) optionValues() string {
	vals := make([]string, len(v.Options))
	for i, o := range v.Options {
		vals[i] = o.Value
	}
	return strings.Join(vals, ", ")
}

func isTrueFalse(s string) bool {
	return strings.EqualFold(s, "true") || strings.EqualFold(s, "false")
}

// MadeUp reports whether fjord makes the value up when it is left empty: a
// required secret nobody has to bring. The catalog default is a placeholder
// ("changeme", "your-encryption-key-here") and was what got installed. An
// optional one stays empty: empty can mean "off" (paperless makes no admin).
func (v Var) MadeUp() bool {
	return v.Type == "secret" && !v.Optional && !v.Given
}

// A Choice is a question the stack asks at install (x-fjord.choices):
// which database, with or without a part. The compose in the manifest is
// the default answer; each Option says what to add, drop, set and ask for.
type Choice struct {
	ID      string
	Kind    string // "database" | "part"
	Label   string
	Doc     string
	Default string
	Options []Option
}

// Option is one answer. Env is set on the stack's variables, Defaults seed
// variables the added services need, Secrets are made up when left empty,
// Services is a compose fragment to add, DependsOn makes the app wait for
// what it brought, Drop removes services, Ask lists what the person must
// give (a database they already run).
type Option struct {
	ID        string
	Label     string
	Doc       string
	Env       map[string]string
	Defaults  map[string]string
	Secrets   []string
	Services  string
	DependsOn map[string][]string
	Drop      []string
	Ask       []Ask
	// Hostnames is the option's share of the stack's hostnames: a service it
	// adds -> the variable that carries its host name.
	Hostnames map[string]string
	// Appjail is the option's AppJail form, nil when it adds no jails.
	Appjail *OptionAppjail
}

// OptionAppjail is what an option adds to the AppJail bundle: director
// services and volumes (YAML, as the bundle's director writes them), files
// they reference beside director.yml, and director service -> the variable
// that carries its host name.
type OptionAppjail struct {
	Director  string
	Files     map[string]string
	Hostnames map[string]string
}

// Ask is a value an option needs from the person: shown only when the
// option is picked, required.
type Ask struct {
	Name    string
	Label   string
	Default string
	Type    string // "string" | "secret"
	Values  map[string]string
}

// Option returns a choice's option by id, or nil.
func (c *Choice) Option(id string) *Option {
	for i := range c.Options {
		if c.Options[i].ID == id {
			return &c.Options[i]
		}
	}
	return nil
}

// Hardware declares optional or required host device intent (x-fjord.hardware).
type Hardware struct {
	GPU *GPUConfig `yaml:"gpu,omitempty" json:"gpu,omitempty"`
}

// GPUConfig declares how an app uses a host GPU (render nodes only).
type GPUConfig struct {
	Mode     string            `yaml:"mode,omitempty" json:"mode,omitempty"`
	API      []string          `yaml:"api,omitempty" json:"api,omitempty"`
	Vendors  []string          `yaml:"vendors,omitempty" json:"vendors,omitempty"`
	Reason   string            `yaml:"reason,omitempty" json:"reason,omitempty"`
	Hint     string            `yaml:"hint,omitempty" json:"hint,omitempty"`
	Env      map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Services []string          `yaml:"services,omitempty" json:"services,omitempty"`
}

// Manifest is a parsed x-fjord manifest: the compose half (x-fjord stripped,
// ${VAR} placeholders intact) plus the variable declarations. WebPort/WebHTTPS
// carry the catalog's web-endpoint hint (from the image's cit config) -- may be
// a literal port or a "${VAR}" reference resolved from the stack's .env.
type Manifest struct {
	compose   string
	appjail   *AppjailBundle
	Variables []Var
	Class     string
	Notes     string
	WebPort   string
	WebHTTPS  bool
	// OwnOrigin (info.own_origin): the app checks Origin and Referer against
	// its own address, so a names provider sends them as that (UniFi).
	OwnOrigin bool
	// NameEnv (info.name_env): variables fjord fills with the names a
	// names provider gives the app, by template: {name} is the main name
	// (sabnzbd.home.example.com), {names} every name, comma-separated. For
	// apps that refuse a name they were not told (SABnzbd's host_whitelist)
	// or need their own address (a base URL).
	NameEnv map[string]string
	// Networking is the app's own answer to "which service goes where": a map
	// of service name to a network SPEC, with "*" standing for every service
	// not named. The specs are Default (whatever the install was told to use)
	// and Private (a segment only this stack can reach); anything else is a
	// network name to use as it stands.
	//
	// A stack knows which of its services is the one people open and which are
	// its database and cache; the person installing it does not, and should
	// not have to say. Without this, putting immich on a network put its
	// postgres on that network too.
	Networking map[string]string
	// Hostnames maps a service to the environment variable that carries its
	// address for the rest of the stack: immich's database -> DB_HOSTNAME.
	//
	// With container DNS a service is reachable at its own name, so fjord
	// writes the NAME, not an address -- no pinning, no allocation, nothing
	// to decide at install. The bundle keeps localhost as its default, which
	// is right for a stack that shares one network stack and wrong the moment
	// its parts are given their own.
	Hostnames map[string]string
	// Choices are the questions the stack asks; empty for most apps.
	Choices []Choice
	// Login is how to sign in to the app, nil when it says nothing.
	Login *Login
	// Names is set when the app gives other apps names (x-fjord.provides
	// .names): fjord pairs with it at install and creates names through
	// its API.
	Names *NamesProvider
	// Requires names host doctor check IDs that must pass before installing
	// this app (e.g. ["linuxulator"]).
	Requires []string `yaml:"requires,omitempty" json:"requires,omitempty"`
	// Hardware declares optional or required host device intent (e.g. GPU).
	Hardware *Hardware `yaml:"hardware,omitempty" json:"hardware,omitempty"`
	// MinCatalogVersion is the minimum catalog schema version required to
	// install this manifest (x-fjord.min_catalog_version; empty means 0.1).
	MinCatalogVersion string `yaml:"min_catalog_version,omitempty" json:"min_catalog_version,omitempty"`
	// picked are the options ApplyChoices chose, one per choice.
	picked []*Option
}

// Picked are the options the last ApplyChoices chose, one per choice, in the
// order of Choices.
func (m *Manifest) Picked() []*Option { return m.picked }

// Network specs a manifest may give a service.
const (
	// NetworkDefault is what the install was told to use.
	NetworkDefault = "default"
	// NetworkPrivate is a segment only this stack's own services can reach.
	NetworkPrivate = "private"
	// NetworkEveryOther is the key standing for every service not named.
	NetworkEveryOther = "*"
)

// AppjailBundle is the dbuild-rendered AppJail deploy bundle carried inline in
// the manifest under x-fjord.appjail. The appjail engine runs these verbatim
// via appjail-director instead of translating the compose itself; fjord fills
// the placeholder .env (WEB_PORT + one var per volume device) at install.
type AppjailBundle struct {
	Director     string `yaml:"director"`
	Makejail     string `yaml:"makejail"`
	TemplateConf string `yaml:"template_conf"`
	EnvDefaults  string `yaml:"env_defaults"`
	// Extras are further bundle files (a sidecar's own jail template),
	// written next to director.yml under their own names.
	Extras map[string]string `yaml:"extras"`
}

// Compose returns the compose YAML with the x-fjord block removed and the
// ${VAR} placeholders left in place (podman-compose substitutes them from .env).
func (m *Manifest) Compose() string { return m.compose }

// WebContainerPort is the port the web UI listens on inside the container:
// the container side of the ports entry published as WebPort. WebPort is a
// host-side value (usually "${WEB_PORT}"), which is meaningless for a stack
// on a macvlan address, where the app answers on its own port. Falls back to
// the variable's default, then a literal WebPort; "" when unknown.
func (m *Manifest) WebContainerPort() string {
	if m.WebPort == "" {
		return ""
	}
	re := regexp.MustCompile(`(?m)^\s*-\s*["']?` + regexp.QuoteMeta(m.WebPort) + `:(\d{2,5})(?:/tcp)?["']?\s*$`)
	if mm := re.FindStringSubmatch(m.compose); mm != nil {
		return mm[1]
	}
	if name := strings.TrimSuffix(strings.TrimPrefix(m.WebPort, "${"), "}"); name != m.WebPort {
		for _, v := range m.Variables {
			if v.Name == name && isPort(v.Default) {
				return v.Default
			}
		}
		return ""
	}
	if isPort(m.WebPort) {
		return m.WebPort
	}
	return ""
}

func isPort(s string) bool {
	if len(s) < 2 || len(s) > 5 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Appjail returns the AppJail director bundle, or nil when the app declares no
// appjail support (appjail: false, or no bundle was rendered at catalog time).
func (m *Manifest) Appjail() *AppjailBundle { return m.appjail }

// xfVar mirrors the on-disk x-fjord variable shape for decoding.
type xfVar struct {
	Name            string      `yaml:"name"`
	Type            string      `yaml:"type"`
	Default         string      `yaml:"default"`
	Label           string      `yaml:"label"`
	Image           string      `yaml:"image"`
	Optional        bool        `yaml:"optional"`
	Generate        *bool       `yaml:"generate"`
	Format          string      `yaml:"format"`
	On              string      `yaml:"on"`
	Off             string      `yaml:"off"`
	Min             *int        `yaml:"min"`
	Max             *int        `yaml:"max"`
	Options         []VarOption `yaml:"options"`
	Level           string      `yaml:"level"`
	Needs           string      `yaml:"needs"`
	BehindProxy     *string     `yaml:"behind_proxy"`
	HostPermissions *struct {
		Uid  int    `yaml:"uid"`
		Gid  int    `yaml:"gid"`
		Mode string `yaml:"mode"`
	} `yaml:"host_permissions"`
}

// Parse splits a manifest into its compose half and its variables.
func Parse(manifestYAML string) (*Manifest, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(manifestYAML), &doc); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("manifest is not a YAML mapping")
	}
	root := doc.Content[0]

	// Split x-fjord out of the top-level mapping; keep everything else as compose.
	var xfNode *yaml.Node
	kept := make([]*yaml.Node, 0, len(root.Content))
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Value == "x-fjord" {
			xfNode = v
			continue
		}
		// Drop the top-level compose project name (the manifest's app id); the
		// stack dir name becomes the project, so status filters + container
		// names track the stack, not the app id.
		if k.Value == "name" {
			continue
		}
		kept = append(kept, k, v)
	}
	if xfNode == nil {
		return nil, fmt.Errorf("manifest has no x-fjord section")
	}
	root.Content = kept

	// Catalog manifests hardcode container_name (e.g. "radarr"), which forces a
	// fixed name -- colliding with any existing container of that name and
	// preventing a second instance. Strip it so each install is self-contained;
	// podman-compose then names the container <stack>_<service>_1. Service-name
	// network aliases are unaffected.
	stripContainerNames(root)

	var xf struct {
		Info struct {
			Class     string            `yaml:"class"`
			Notes     string            `yaml:"notes"`
			WebPort   string            `yaml:"web_port"`
			WebHTTPS  bool              `yaml:"web_https"`
			OwnOrigin bool              `yaml:"own_origin"`
			NameEnv   map[string]string `yaml:"name_env"`
		} `yaml:"info"`
		Variables         []xfVar           `yaml:"variables"`
		Requires          []string          `yaml:"requires"`
		Hardware          *Hardware         `yaml:"hardware"`
		MinCatalogVersion string            `yaml:"min_catalog_version"`
		Appjail           *AppjailBundle    `yaml:"appjail"`
		Networking        map[string]string `yaml:"networking"`
		Hostnames         map[string]string `yaml:"hostnames"`
		Login             *Login            `yaml:"login"`
		Provides          *struct {
			Names *NamesProvider `yaml:"names"`
		} `yaml:"provides"`
		Choices []struct {
			ID      string `yaml:"id"`
			Kind    string `yaml:"kind"`
			Label   string `yaml:"label"`
			Doc     string `yaml:"doc"`
			Default string `yaml:"default"`
			Options []struct {
				ID        string              `yaml:"id"`
				Label     string              `yaml:"label"`
				Doc       string              `yaml:"doc"`
				Env       map[string]string   `yaml:"env"`
				Defaults  map[string]string   `yaml:"defaults"`
				Secrets   []string            `yaml:"secrets"`
				Services  string              `yaml:"services"`
				DependsOn map[string][]string `yaml:"depends_on"`
				Drop      []string            `yaml:"drop"`
				Hostnames map[string]string   `yaml:"hostnames"`
				Appjail   *struct {
					Director  string            `yaml:"director"`
					Files     map[string]string `yaml:"files"`
					Hostnames map[string]string `yaml:"hostnames"`
				} `yaml:"appjail"`
				Ask []struct {
					Name    string            `yaml:"name"`
					Label   string            `yaml:"label"`
					Default string            `yaml:"default"`
					Type    string            `yaml:"type"`
					Values  map[string]string `yaml:"values"`
				} `yaml:"ask"`
			} `yaml:"options"`
		} `yaml:"choices"`
	}
	if err := xfNode.Decode(&xf); err != nil {
		return nil, fmt.Errorf("decode x-fjord: %w", err)
	}
	vars := make([]Var, 0, len(xf.Variables))
	for _, v := range xf.Variables {
		nv := Var{Name: v.Name, Type: v.Type, Default: v.Default, Label: v.Label, Image: v.Image, Optional: v.Optional,
			Given:   v.Generate != nil && !*v.Generate,
			Format:  v.Format,
			On:      v.On,
			Off:     v.Off,
			Min:     v.Min,
			Max:     v.Max,
			Options: v.Options,
			Level:   v.Level,

			NeedsDomain: v.Type == "public_url" && v.Needs == "domain",
			BehindProxy: v.BehindProxy,
		}
		if (nv.Type == "" || nv.Type == "string") && isTrueFalse(nv.Default) {
			nv.Type = "bool"
		}
		if v.HostPermissions != nil {
			nv.Uid, nv.Gid, nv.Mode = v.HostPermissions.Uid, v.HostPermissions.Gid, v.HostPermissions.Mode
		}
		vars = append(vars, nv)
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	enc.Close()

	var choices []Choice
	for _, c := range xf.Choices {
		ch := Choice{ID: c.ID, Kind: c.Kind, Label: c.Label, Doc: c.Doc, Default: c.Default}
		for _, o := range c.Options {
			op := Option{ID: o.ID, Label: o.Label, Doc: o.Doc, Env: o.Env, Defaults: o.Defaults, Secrets: o.Secrets,
				Services: o.Services, DependsOn: o.DependsOn, Drop: o.Drop, Hostnames: o.Hostnames}
			if o.Appjail != nil && o.Appjail.Director != "" {
				op.Appjail = &OptionAppjail{Director: o.Appjail.Director, Files: o.Appjail.Files, Hostnames: o.Appjail.Hostnames}
			}
			for _, a := range o.Ask {
				op.Ask = append(op.Ask, Ask{Name: a.Name, Label: a.Label, Default: a.Default, Type: a.Type, Values: a.Values})
			}
			ch.Options = append(ch.Options, op)
		}
		choices = append(choices, ch)
	}

	m := &Manifest{compose: buf.String(), appjail: xf.Appjail, Variables: vars,
		Class:   xf.Info.Class,
		Notes:   strings.TrimSpace(xf.Info.Notes),
		WebPort: xf.Info.WebPort, WebHTTPS: xf.Info.WebHTTPS, OwnOrigin: xf.Info.OwnOrigin,
		NameEnv:    xf.Info.NameEnv,
		Networking: xf.Networking, Hostnames: xf.Hostnames, Choices: choices, Login: xf.Login,
		Requires:          cleanRequires(xf.Requires),
		Hardware:          cleanHardware(xf.Hardware),
		MinCatalogVersion: strings.TrimSpace(xf.MinCatalogVersion),
	}
	if xf.Provides != nil {
		m.Names = xf.Provides.Names
	}
	for k := range m.NameEnv {
		if !EnvName(k) {
			return nil, fmt.Errorf("info.name_env: %q is not a variable name", k)
		}
	}
	if m.Hardware != nil && m.Hardware.GPU != nil {
		switch m.Hardware.GPU.Mode {
		case "optional", "required":
		default:
			return nil, fmt.Errorf("hardware.gpu.mode: %q must be optional or required", m.Hardware.GPU.Mode)
		}
		for k := range m.Hardware.GPU.Env {
			if !EnvName(k) {
				return nil, fmt.Errorf("hardware.gpu.env: %q is not a variable name", k)
			}
		}
	}
	return m, nil
}

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EnvName reports whether s can name an environment variable.
func EnvName(s string) bool { return envNameRe.MatchString(s) }

func cleanHardware(h *Hardware) *Hardware {
	if h == nil || h.GPU == nil {
		return nil
	}
	g := *h.GPU
	g.Mode = strings.ToLower(strings.TrimSpace(g.Mode))
	if g.Mode == "" {
		g.Mode = "optional"
	}
	g.Reason = strings.TrimSpace(g.Reason)
	g.Hint = strings.TrimSpace(g.Hint)
	g.Services = cleanRequires(g.Services)
	g.API = cleanRequires(g.API)
	g.Vendors = cleanRequires(g.Vendors)
	for i, v := range g.Vendors {
		g.Vendors[i] = strings.ToLower(v)
	}
	return &Hardware{GPU: &g}
}

func cleanRequires(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range raw {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	return out
}

// Login is x-fjord.login. User and Password are each a ${VAR}, filled from
// the stack's .env (a password fjord made up at install), or a literal: the
// app's own default login.
type Login struct {
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	Note     string `yaml:"note"`
}

// NamesProvider is x-fjord.provides.names: an app that puts names in front
// of other apps (radarr.apps.lan) and lets fjord manage them through the
// names API (docs/names-provider.md). A reverse proxy is one; anything
// serving the same calls may declare it. Nothing in fjord is specific to one.
type NamesProvider struct {
	// Port is the container port its HTTPS API answers on (the same one
	// its own page is served on). fjord reaches it where a browser would:
	// the published port on the host, or the container's own address.
	Port int `yaml:"port"`
	// Key is the ${VAR} holding the bearer key fjord sends; a secret fjord
	// makes up at install and the app registers on first start.
	Key string `yaml:"key"`
	// SetupToken, a ${VAR}, is opened as #token=<value> on the app's own
	// page until its setup is done. Optional.
	SetupToken string `yaml:"setup_token"`
	// ClientURL, a ${VAR}, gets the address fjord is opened at (as the
	// install request saw it), so the app can offer a way back. Optional.
	ClientURL string `yaml:"client_url"`
	// ClientID and ClientName, ${VAR}s, get this fjord's permanent id and
	// its name ("fjord on netlab"): the app tells several fjords apart by
	// them. Optional.
	ClientID   string `yaml:"client_id"`
	ClientName string `yaml:"client_name"`
}

// stripContainerNames removes container_name from every service mapping.
func stripContainerNames(root *yaml.Node) {
	services := childByKey(root, "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return
	}
	for i := 1; i < len(services.Content); i += 2 {
		if svc := services.Content[i]; svc.Kind == yaml.MappingNode {
			removeKey(svc, "container_name")
		}
	}
}

func childByKey(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func removeKey(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}
