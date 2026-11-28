package main

import (
	"regexp"
	"sort"
	"strings"

	"github.com/daemonless/fjord/pkg/history"
)

// secretVarName is the UI's isSecret (composeVars.ts): a variable whose value
// is not shown on screen.
var secretVarName = regexp.MustCompile(`(?i)pass|pwd|secret|token|key|credential|auth`)
var urlUserPass = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^:@/\s]+):([^@/\s]+)@`)

// redactTextSecrets scrubs URL credentials, Authorization headers, KEY=val
// secret patterns, and any literal secret values declared in a stack's .env
// (length >= 6) from text before persisting it in History.
func redactTextSecrets(text, env string) string {
	if text == "" {
		return ""
	}
	var vals []string
	seen := map[string]bool{}
	for _, l := range strings.Split(env, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		k, v, ok := strings.Cut(t, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(strings.TrimPrefix(k, "export "))
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if secretVarName.MatchString(k) && len(v) >= 6 && !seen[v] {
			seen[v] = true
			vals = append(vals, v)
		}
	}
	// Longest values first so a shorter secret never partially masks a longer one.
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	for _, v := range vals {
		text = strings.ReplaceAll(text, v, "[redacted]")
	}
	return history.RedactLine(text)
}

// redactSecrets empties the value of every secret-named KEY=value line in a
// .env text (plus any explicitly listed secret variable names) and strips
// inline URL credentials; every other line stays as written.
func redactSecrets(env string, extra ...map[string]bool) string {
	lines := strings.Split(env, "\n")
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		k, v, ok := strings.Cut(t, "=")
		k = strings.TrimSpace(strings.TrimPrefix(k, "export "))
		if !ok {
			continue
		}
		isExtra := false
		for _, m := range extra {
			if m[k] {
				isExtra = true
				break
			}
		}
		if isExtra || secretVarName.MatchString(k) {
			lines[i] = k + "="
		} else if urlUserPass.MatchString(v) {
			lines[i] = k + "=" + urlUserPass.ReplaceAllString(v, "${1}:@")
		}
	}
	return strings.Join(lines, "\n")
}
