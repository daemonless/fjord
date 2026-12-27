package manifest

import (
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
)

// woodpecker installed with WOODPECKER_AGENT_SECRET=change-me-to-a-long-random-string:
// the catalog's placeholder was the secret. A required secret left empty is
// made up; one typed, kept from old data, optional or given is left alone.
func TestMakeUpSecrets(t *testing.T) {
	m := &Manifest{Variables: []Var{
		{Name: "AGENT_SECRET", Type: "secret", Default: "change-me"},
		{Name: "TYPED", Type: "secret"},
		{Name: "ADMIN_PASSWORD", Type: "secret", Optional: true},
		{Name: "TUNNEL_TOKEN", Type: "secret", Given: true},
		{Name: "TZ", Type: "string"},
	}}
	values := map[string]string{"TYPED": "mine"}
	made := m.MakeUpSecrets(values)
	if strings.Join(made, ",") != "AGENT_SECRET" {
		t.Errorf("made up %v, want [AGENT_SECRET]", made)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(values["AGENT_SECRET"]) {
		t.Errorf("AGENT_SECRET = %q, want 64 hex characters", values["AGENT_SECRET"])
	}
	for k, want := range map[string]string{"TYPED": "mine", "ADMIN_PASSWORD": "", "TUNNEL_TOKEN": "", "TZ": ""} {
		if values[k] != want {
			t.Errorf("%s = %q, want %q", k, values[k], want)
		}
	}
	other := map[string]string{}
	m.MakeUpSecrets(other)
	if other["AGENT_SECRET"] == values["AGENT_SECRET"] {
		t.Error("two installs got the same secret")
	}
}

// `generate: false` in the manifest marks a secret only its owner has.
func TestParseGenerateFalse(t *testing.T) {
	m, err := Parse(`services:
  app:
    image: x
x-fjord:
  variables:
    - name: TUNNEL_TOKEN
      type: secret
      generate: false
    - name: KEY
      type: secret
`)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Variables[0].Given || m.Variables[0].MadeUp() {
		t.Errorf("TUNNEL_TOKEN: Given=%v MadeUp=%v, want given, not made up", m.Variables[0].Given, m.Variables[0].MadeUp())
	}
	if m.Variables[1].Given || !m.Variables[1].MadeUp() {
		t.Errorf("KEY: Given=%v MadeUp=%v, want made up", m.Variables[1].Given, m.Variables[1].MadeUp())
	}
}

// cloudflared installed with TUNNEL_TOKEN=YOUR_CLOUDFLARE_TOKEN_HERE and
// crash-looped: a given secret left empty is refused, never the placeholder.
func TestResolveGivenSecretNeverDefault(t *testing.T) {
	m := &Manifest{Variables: []Var{
		{Name: "TUNNEL_TOKEN", Type: "secret", Default: "YOUR_CLOUDFLARE_TOKEN_HERE", Given: true},
	}}
	if _, err := m.Resolve(map[string]string{}, "x", "/root"); err == nil || !strings.Contains(err.Error(), "TUNNEL_TOKEN") {
		t.Fatalf("empty given secret: err %v, want a refusal naming it", err)
	}
	res, err := m.Resolve(map[string]string{"TUNNEL_TOKEN": "eyJh"}, "x", "/root")
	if err != nil || res.Env["TUNNEL_TOKEN"] != "eyJh" {
		t.Fatalf("typed token: %v %q", err, res.Env["TUNNEL_TOKEN"])
	}
	m.Variables[0].Optional = true
	if res, err := m.Resolve(map[string]string{}, "x", "/root"); err != nil || res.Env["TUNNEL_TOKEN"] != "" {
		t.Fatalf("optional given secret: %v %q, want empty", err, res.Env["TUNNEL_TOKEN"])
	}
}

// The login's password is one a person can type; every other secret stays
// 64 hex characters.
func TestLoginSecretIsTypeable(t *testing.T) {
	m, err := Parse(`services:
  app:
    image: x
x-fjord:
  info:
    id: app
  login:
    user: admin
    password: ${PASSWORD}
  variables:
    - name: PASSWORD
      type: secret
    - name: KEY
      type: secret
`)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	m.MakeUpSecrets(values)
	if p := values["PASSWORD"]; len(p) != 20 || strings.Trim(p, loginChars) != "" {
		t.Errorf("login password %q", p)
	}
	if k := values["KEY"]; len(k) != 64 {
		t.Errorf("other secret %q", k)
	}
}

// `format: base64` makes 32 random bytes encoded as standard base64 (44 chars)
// for apps that decode a 32-byte key directly, while leaving hex and login
// passwords unchanged.
func TestMakeUpSecretsBase64(t *testing.T) {
	m, err := Parse(`services:
  app:
    image: x
x-fjord:
  info:
    id: app
  login:
    user: admin
    password: ${PASSWORD}
  variables:
    - name: ENCRYPTION_KEY
      type: secret
      format: base64
    - name: HEX_KEY
      type: secret
    - name: PASSWORD
      type: secret
`)
	if err != nil {
		t.Fatal(err)
	}
	if m.Variables[0].Format != "base64" {
		t.Fatalf("parsed Format = %q, want base64", m.Variables[0].Format)
	}

	first := map[string]string{}
	made := m.MakeUpSecrets(first)
	if strings.Join(made, ",") != "ENCRYPTION_KEY,HEX_KEY,PASSWORD" {
		t.Fatalf("made = %v", made)
	}
	raw, err := base64.StdEncoding.DecodeString(first["ENCRYPTION_KEY"])
	if err != nil {
		t.Fatalf("ENCRYPTION_KEY %q is not valid base64: %v", first["ENCRYPTION_KEY"], err)
	}
	if len(first["ENCRYPTION_KEY"]) != 44 || len(raw) != 32 {
		t.Errorf("ENCRYPTION_KEY len=%d decoded=%d, want 44 chars / 32 bytes", len(first["ENCRYPTION_KEY"]), len(raw))
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(first["HEX_KEY"]) {
		t.Errorf("HEX_KEY = %q, want 64 hex characters", first["HEX_KEY"])
	}
	if p := first["PASSWORD"]; len(p) != 20 || strings.Trim(p, loginChars) != "" {
		t.Errorf("PASSWORD = %q, want 20-char login secret", p)
	}

	second := map[string]string{}
	m.MakeUpSecrets(second)
	if second["ENCRYPTION_KEY"] == first["ENCRYPTION_KEY"] {
		t.Error("two calls generated the same base64 secret")
	}
}

// `format: password` produces a 20-char password guaranteed to include
// lowercase, uppercase, digit, and safe symbol characters, and takes
// precedence over the default alphanumeric loginSecret when attached to
// login.password.
func TestMakeUpSecretsPasswordFormat(t *testing.T) {
	m, err := Parse(`services:
  app:
    image: x
x-fjord:
  info:
    id: app
  login:
    user: admin
    password: ${ADMIN_PASSWORD}
  variables:
    - name: ADMIN_PASSWORD
      type: secret
      format: password
    - name: API_PASSWORD
      type: secret
      format: password
`)
	if err != nil {
		t.Fatal(err)
	}
	if m.Variables[0].Format != "password" {
		t.Fatalf("parsed Format = %q, want password", m.Variables[0].Format)
	}

	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		vals := map[string]string{}
		m.MakeUpSecrets(vals)
		for _, k := range []string{"ADMIN_PASSWORD", "API_PASSWORD"} {
			p := vals[k]
			if len(p) != 20 {
				t.Fatalf("%s len = %d, want 20 (%q)", k, len(p), p)
			}
			if strings.Trim(p, passwordAll) != "" {
				t.Fatalf("%s has unexpected chars: %q", k, p)
			}
			if !strings.ContainsAny(p, passwordLower) ||
				!strings.ContainsAny(p, passwordUpper) ||
				!strings.ContainsAny(p, passwordDigit) ||
				!strings.ContainsAny(p, passwordSymbol) {
				t.Fatalf("%s missing required character class: %q", k, p)
			}
			if seen[p] {
				t.Fatalf("duplicate password generated: %q", p)
			}
			seen[p] = true
		}
	}
}
