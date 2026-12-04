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
var urlUserPass = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^@/?#\s'"` + "`" + `]+)@`)

func redactURLUserPass(v string) string {
	return urlUserPass.ReplaceAllStringFunc(v, func(m string) string {
		sub := urlUserPass.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		scheme, userinfo := sub[1], sub[2]
		if user, pass, ok := strings.Cut(userinfo, ":"); ok {
			if pass == "" {
				return m
			}
			return scheme + user + ":@"
		}
		return scheme + "@"
	})
}

func (s *server) stackEnv(name string) string {
	if s != nil && s.manager != nil {
		if st, err := s.manager.Get(name); err == nil && st != nil {
			return st.Env
		}
	}
	return ""
}

// redactTextSecrets scrubs URL credentials, Authorization headers, KEY=val
// secret patterns, and any literal secret values declared in a stack's .env
// (length >= 6) from text before persisting it in History or state.json.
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
		for _, sub := range urlUserPass.FindAllStringSubmatch(v, -1) {
			cred := sub[2]
			if _, pass, ok := strings.Cut(cred, ":"); ok {
				cred = pass
			}
			if len(cred) >= 6 && !seen[cred] {
				seen[cred] = true
				vals = append(vals, cred)
			}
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
		k, v, ok := strings.Cut(l, "=")
		k = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(k), "export "))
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
			lines[i] = k + "=" + redactURLUserPass(v)
		}
	}
	return strings.Join(lines, "\n")
}
