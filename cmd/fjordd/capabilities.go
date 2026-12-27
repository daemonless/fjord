package main

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/daemonless/fjord/pkg/manifest"
)

type elevatedSpec struct {
	Compose  string
	Env      map[string]string
	Director string
	Makejail string
	StackDir string
}

type elevatedConfig struct {
	AppDataLocations []string
	FolderSets       []FolderSet
}

func (s *server) elevatedCapConfig() elevatedConfig {
	return elevatedConfig{
		AppDataLocations: s.appDataLocations(),
		FolderSets:       loadSettings(s.fjordRoot).FolderSets,
	}
}

func (cfg elevatedConfig) allowedRoots() []string {
	roots := make([]string, 0, len(cfg.AppDataLocations)+len(cfg.FolderSets))
	roots = append(roots, cfg.AppDataLocations...)
	for _, fs := range cfg.FolderSets {
		roots = append(roots, fs.Folders...)
	}
	return roots
}

var stackControlNames = map[string]bool{
	"compose.yaml":         true,
	"compose.yml":          true,
	"docker-compose.yaml":  true,
	"docker-compose.yml":   true,
	".env":                 true,
	"state.json":           true,
	"appjail-director.yml": true,
	"makejail":             true,
	"template.conf":        true,
}

func normalizePosixPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	isAbs := strings.HasPrefix(trimmed, "/")
	parts := strings.Split(trimmed, "/")
	stack := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(stack) > 0 && stack[len(stack)-1] != ".." {
				stack = stack[:len(stack)-1]
			} else if !isAbs {
				stack = append(stack, "..")
			}
		} else {
			stack = append(stack, part)
		}
	}
	if isAbs {
		return "/" + strings.Join(stack, "/")
	}
	if len(stack) == 0 {
		return "."
	}
	return strings.Join(stack, "/")
}

func hasDotDotSegment(p string) bool {
	for _, part := range strings.Split(strings.TrimSpace(p), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func stripOuterQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			s = s[1 : len(s)-1]
		}
	}
	return strings.TrimSpace(s)
}

func isTruthyYamlBool(val any) bool {
	switch v := val.(type) {
	case bool:
		return v
	case int:
		return v == 1
	case int64:
		return v == 1
	case uint64:
		return v == 1
	case float64:
		return v == 1
	case string:
		norm := strings.ToLower(stripOuterQuotes(v))
		return norm == "true" || norm == "yes" || norm == "on" || norm == "1"
	default:
		return false
	}
}

func hasRemotePrefix(s string) bool {
	return len(s) >= 6 && (strings.EqualFold(s[:6], "nfs://") || strings.EqualFold(s[:6], "smb://"))
}

func isWithinAllowedPath(hostPath string, allowedRoots []string) bool {
	if hasDotDotSegment(hostPath) {
		return false
	}
	norm := normalizePosixPath(hostPath)
	if norm == "" {
		return true
	}
	if norm == "/etc/localtime" {
		return true
	}
	for _, rawRoot := range allowedRoots {
		if hasDotDotSegment(rawRoot) {
			continue
		}
		root := normalizePosixPath(rawRoot)
		if root == "" || root == "/" {
			continue
		}
		if norm == root || strings.HasPrefix(norm, root+"/") {
			return true
		}
	}
	return false
}

// parseCapabilityEnv reads KEY=VALUE lines from .env text, stripping optional
// export prefixes, matching outer quotes, and unquoted inline comments so
// quoted or exported paths cannot evade capability checks.
func parseCapabilityEnv(env string) map[string]string {
	var out map[string]string
	for _, line := range strings.Split(env, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if after, ok := cutExportPrefix(line); ok {
			line = after
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if key == "" {
			continue
		}
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') {
			q := val[0]
			if end := findClosingQuote(val, q); end > 0 {
				inner := val[1:end]
				if q == '"' {
					inner = unescapeDoubleQuoted(inner)
				}
				val = inner
			}
		} else if idx := strings.Index(val, " #"); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		} else if idx := strings.Index(val, "\t#"); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		}
		if out == nil {
			out = map[string]string{}
		}
		out[key] = val
	}
	return out
}

func cutExportPrefix(line string) (string, bool) {
	if !strings.HasPrefix(line, "export") || len(line) <= 6 {
		return "", false
	}
	if line[6] != ' ' && line[6] != '\t' {
		return "", false
	}
	return strings.TrimSpace(line[6:]), true
}

func findClosingQuote(s string, q byte) int {
	for i := 1; i < len(s); i++ {
		if q == '"' && s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == q {
			rest := strings.TrimSpace(s[i+1:])
			if rest == "" || strings.HasPrefix(rest, "#") {
				return i
			}
			return -1
		}
	}
	return -1
}

func unescapeDoubleQuoted(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case '"', '\\', '$':
				b.WriteByte(s[i])
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

const dollarPlaceholder = "\x00DOLLAR\x00"

// expandComposeEnv expands $VAR and ${VAR...} references (including :-, -, :=,
// =, :+, +, :?, ? and nested defaults) iteratively against env while keeping $$
// literal.
func expandComposeEnv(s string, env map[string]string) string {
	if !strings.ContainsRune(s, '$') || len(env) == 0 && !strings.Contains(s, "${") && !strings.Contains(s, "$$") {
		return s
	}
	cur := strings.ReplaceAll(s, "$$", dollarPlaceholder)
	seen := map[string]bool{cur: true}
	for pass := 0; pass < 16; pass++ {
		if !strings.ContainsRune(cur, '$') {
			break
		}
		next := expandVarsOnce(cur, env)
		if next == cur || seen[next] {
			break
		}
		seen[next] = true
		cur = next
	}
	return strings.ReplaceAll(cur, dollarPlaceholder, "$")
}

func expandVarsOnce(s string, env map[string]string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		if s[i+1] == '{' {
			end := matchClosingBrace(s, i+1)
			if end < 0 {
				b.WriteByte(s[i])
				continue
			}
			expr := s[i+2 : end]
			b.WriteString(evalBraceExpr(expr, env))
			i = end
			continue
		}
		if isVarStart(s[i+1]) {
			j := i + 2
			for j < len(s) && isVarChar(s[j]) {
				j++
			}
			name := s[i+1 : j]
			b.WriteString(env[name])
			i = j - 1
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func matchClosingBrace(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		if s[i] == '{' {
			depth++
		} else if s[i] == '}' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isVarStart(c byte) bool {
	return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func isVarChar(c byte) bool {
	return isVarStart(c) || (c >= '0' && c <= '9')
}

func evalBraceExpr(expr string, env map[string]string) string {
	end := 0
	for end < len(expr) && isVarChar(expr[end]) {
		end++
	}
	if end == 0 {
		return ""
	}
	name := expr[:end]
	rest := expr[end:]
	val, exists := env[name]
	if rest == "" {
		return val
	}
	switch {
	case strings.HasPrefix(rest, ":-"), strings.HasPrefix(rest, ":="):
		if val != "" {
			return val
		}
		return expandVarsOnce(rest[2:], env)
	case strings.HasPrefix(rest, "-"), strings.HasPrefix(rest, "="):
		if exists {
			return val
		}
		return expandVarsOnce(rest[1:], env)
	case strings.HasPrefix(rest, ":+"):
		if val != "" {
			return expandVarsOnce(rest[2:], env)
		}
		return ""
	case strings.HasPrefix(rest, "+"):
		if exists {
			return expandVarsOnce(rest[1:], env)
		}
		return ""
	case strings.HasPrefix(rest, ":?"), strings.HasPrefix(rest, "?"):
		return val
	default:
		return val
	}
}

type namedYamlNode struct {
	name string
	node *yaml.Node
}

func yamlDeref(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}

func yamlMappingEntriesMerged(m *yaml.Node) []namedYamlNode {
	return yamlMappingEntriesMergedSeen(m, map[*yaml.Node]bool{})
}

func yamlMappingEntriesMergedSeen(m *yaml.Node, seen map[*yaml.Node]bool) []namedYamlNode {
	m = yamlDeref(m)
	if m == nil || m.Kind != yaml.MappingNode || seen[m] {
		return nil
	}
	seen[m] = true
	defer delete(seen, m)

	var out []namedYamlNode
	idxByName := map[string]int{}
	add := func(name string, node *yaml.Node) {
		if _, ok := idxByName[name]; ok {
			return
		}
		idxByName[name] = len(out)
		out = append(out, namedYamlNode{name: name, node: yamlDeref(node)})
	}

	var merges []*yaml.Node
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i].Value
		v := yamlDeref(m.Content[i+1])
		if k == "<<" {
			merges = append(merges, v)
			continue
		}
		add(k, v)
	}
	for _, mv := range merges {
		if mv == nil {
			continue
		}
		switch mv.Kind {
		case yaml.MappingNode:
			for _, e := range yamlMappingEntriesMergedSeen(mv, seen) {
				add(e.name, e.node)
			}
		case yaml.SequenceNode:
			for _, item := range mv.Content {
				item = yamlDeref(item)
				if item != nil && item.Kind == yaml.MappingNode {
					for _, e := range yamlMappingEntriesMergedSeen(item, seen) {
						add(e.name, e.node)
					}
				}
			}
		}
	}
	return out
}

func yamlMapChildMerged(m *yaml.Node, key string) *yaml.Node {
	for _, e := range yamlMappingEntriesMerged(m) {
		if e.name == key {
			return e.node
		}
	}
	return nil
}

func collectComposeDoc(composeText string, choices []manifest.Choice, picks map[string]string) (*yaml.Node, []namedYamlNode, []namedYamlNode) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(composeText), &doc); err != nil || len(doc.Content) == 0 {
		return nil, nil, nil
	}
	root := yamlDeref(doc.Content[0])
	if root == nil || root.Kind != yaml.MappingNode {
		return nil, nil, nil
	}
	svcs := yamlMappingEntriesMerged(yamlMapChildMerged(root, "services"))
	vols := yamlMappingEntriesMerged(yamlMapChildMerged(root, "volumes"))

	dropped := map[string]bool{}
	for _, c := range choices {
		pickID := picks[c.ID]
		if pickID == "" {
			pickID = c.Default
		}
		opt := c.Option(pickID)
		if opt == nil {
			continue
		}
		for _, d := range opt.Drop {
			dropped[d] = true
		}
	}
	if len(dropped) > 0 {
		kept := make([]namedYamlNode, 0, len(svcs))
		for _, s := range svcs {
			if !dropped[s.name] {
				kept = append(kept, s)
			}
		}
		svcs = kept
	}

	svcIdx := make(map[string]int, len(svcs))
	for i, s := range svcs {
		svcIdx[s.name] = i
	}
	for _, c := range choices {
		pickID := picks[c.ID]
		if pickID == "" {
			pickID = c.Default
		}
		opt := c.Option(pickID)
		if opt == nil || strings.TrimSpace(opt.Services) == "" {
			continue
		}
		var sDoc yaml.Node
		if err := yaml.Unmarshal([]byte(opt.Services), &sDoc); err != nil || len(sDoc.Content) == 0 {
			continue
		}
		for _, entry := range yamlMappingEntriesMerged(sDoc.Content[0]) {
			if idx, ok := svcIdx[entry.name]; ok {
				svcs[idx].node = entry.node
			} else {
				svcIdx[entry.name] = len(svcs)
				svcs = append(svcs, entry)
			}
		}
	}
	return root, svcs, vols
}

type capKind int

const (
	capPrivileged capKind = iota
	capCapAdd
	capDevice
	capHostNamespace
	capSecurityOpt
	capJailAnnotation
	capBindMount
	capDirectorOption
	capDirectorMakejail
	capMakejail
)

type capFinding struct {
	kind       capKind
	scope      string
	token      string
	scopedKey  string
	labelValue string
	cliExempt  bool
}

type capScanRequest struct {
	compose      string
	choices      []manifest.Choice
	picks        map[string]string
	env          map[string]string
	director     string
	makejail     string
	stackDir     string
	allowedRoots []string
	offHost      []string
	resolveMount func(rawSource string) (candidates []string, exempt bool)
}

type capScanResult struct {
	findings  []capFinding
	svcExec   map[string]string
	svcHasCap map[string]bool
}

// scanCapabilities is the single shared merged-YAML scanner used by both
// server step-up enforcement (elevatedCapabilities / newElevatedCapabilities)
// and CLI/wizard capability previews (detectHostCapabilities).
func scanCapabilities(req capScanRequest) capScanResult {
	var findings []capFinding
	svcExec := map[string]string{}
	svcHasCap := map[string]bool{}

	emit := func(f capFinding) {
		if f.token == "" {
			return
		}
		if f.scopedKey == "" {
			f.scopedKey = f.scope + "|" + f.token
		}
		if f.scope != "" {
			svcHasCap[f.scope] = true
		}
		findings = append(findings, f)
	}
	emitSimple := func(kind capKind, scope, tok, label string) {
		emit(capFinding{kind: kind, scope: scope, token: tok, labelValue: label})
	}

	emitBind := func(scope, target string, readOnly bool) {
		modeSuffix := ":rw"
		if readOnly {
			modeSuffix = ":ro"
		}
		tok := "bind:" + target
		emit(capFinding{kind: capBindMount, scope: scope, token: tok, scopedKey: scope + "|" + tok + modeSuffix, labelValue: target})
	}

	expandStr := func(s string) string {
		return strings.TrimSpace(expandComposeEnv(s, req.env))
	}
	expandMode := func(n *yaml.Node) string {
		if n == nil || n.Tag == "!!null" {
			return ""
		}
		return strings.ToLower(stripOuterQuotes(expandStr(n.Value)))
	}

	checkExpandedMount := func(scope, rawSource, emptyTarget, expanded string, forceBind, readOnly bool) {
		if expanded == "" {
			if forceBind {
				emitBind(scope, emptyTarget, readOnly)
			}
			return
		}
		if strings.ContainsRune(expanded, '$') {
			emitBind(scope, rawSource, readOnly)
			return
		}
		if hasRemotePrefix(expanded) {
			return
		}
		isHostBind := forceBind ||
			strings.HasPrefix(expanded, "/") ||
			strings.HasPrefix(expanded, "./") ||
			strings.HasPrefix(expanded, "../") ||
			strings.HasPrefix(expanded, "~/") ||
			expanded == "." ||
			expanded == ".." ||
			expanded == "~" ||
			hasDotDotSegment(expanded) ||
			hasDotDotSegment(rawSource)
		if !isHostBind {
			return
		}
		norm := normalizePosixPath(expanded)
		if norm == "" {
			norm = rawSource
		}
		if strings.HasPrefix(expanded, "/") {
			if hasDotDotSegment(rawSource) || hasDotDotSegment(expanded) || !isAllowedHostPath(expanded, req.allowedRoots) {
				emitBind(scope, norm, readOnly)
			}
			return
		}
		if expanded == "~" || strings.HasPrefix(expanded, "~/") {
			emitBind(scope, norm, readOnly)
			return
		}
		if !hasDotDotSegment(rawSource) && !hasDotDotSegment(expanded) &&
			req.stackDir != "" && isSafeRelativeStackPath(norm, req.stackDir, req.allowedRoots) {
			return
		}
		emitBind(scope, norm, readOnly)
	}

	checkMountWithFallback := func(scope, rawSource, emptyTarget string, forceBind, readOnly bool) {
		rawSource = strings.TrimSpace(rawSource)
		if rawSource == "" {
			if forceBind {
				emitBind(scope, emptyTarget, readOnly)
			}
			return
		}
		if hasRemotePrefix(rawSource) {
			return
		}
		if req.resolveMount != nil {
			cands, exempt := req.resolveMount(rawSource)
			if exempt {
				return
			}
			if len(cands) == 0 {
				if forceBind {
					emitBind(scope, emptyTarget, readOnly)
				}
				return
			}
			for _, cand := range cands {
				checkExpandedMount(scope, rawSource, emptyTarget, cand, forceBind, readOnly)
			}
			return
		}
		checkExpandedMount(scope, rawSource, emptyTarget, expandStr(rawSource), forceBind, readOnly)
	}
	checkMountScoped := func(scope, rawSource string, forceBind, readOnly bool) {
		checkMountWithFallback(scope, rawSource, strings.TrimSpace(rawSource), forceBind, readOnly)
	}
	checkMount := func(rawSource string, forceBind bool) {
		checkMountScoped("", rawSource, forceBind, false)
	}

	if strings.TrimSpace(req.compose) != "" {
		root, svcs, vols := collectComposeDoc(req.compose, req.choices, req.picks)
		for _, svc := range svcs {
			if svc.node == nil || svc.node.Kind != yaml.MappingNode {
				continue
			}
			scope := "svc:" + svc.name
			svcExec[scope] = composeServiceExecSignature(svc.node, req.env)

			if privNode := yamlMapChildMerged(svc.node, "privileged"); privNode != nil && privNode.Tag != "!!null" {
				if privNode.Kind == yaml.ScalarNode {
					if isTruthyYamlBool(expandStr(privNode.Value)) {
						emitSimple(capPrivileged, scope, "privileged", "")
					}
				} else {
					var privVal any
					if privNode.Decode(&privVal) == nil && isTruthyYamlBool(privVal) {
						emitSimple(capPrivileged, scope, "privileged", "")
					}
				}
			}
			if capNode := yamlMapChildMerged(svc.node, "cap_add"); capNode != nil && capNode.Kind == yaml.SequenceNode {
				for _, item := range capNode.Content {
					item = yamlDeref(item)
					if item == nil {
						continue
					}
					if raw := expandStr(item.Value); raw != "" {
						emitSimple(capCapAdd, scope, "cap_add:"+strings.ToUpper(raw), raw)
					}
				}
			}
			if devNode := yamlMapChildMerged(svc.node, "devices"); devNode != nil && devNode.Kind == yaml.SequenceNode {
				for _, item := range devNode.Content {
					item = yamlDeref(item)
					if item == nil {
						continue
					}
					var s string
					switch item.Kind {
					case yaml.ScalarNode:
						s = expandStr(item.Value)
					case yaml.MappingNode:
						srcNode := yamlMapChildMerged(item, "source")
						if srcNode == nil || srcNode.Tag == "!!null" {
							srcNode = yamlMapChildMerged(item, "host")
						}
						if srcNode != nil && srcNode.Tag != "!!null" {
							s = expandStr(srcNode.Value)
						}
					}
					if s == "" {
						continue
					}
					src, _, _ := strings.Cut(s, ":")
					src = strings.TrimSpace(src)
					if src == "" {
						src = s
					}
					emitSimple(capDevice, scope, "device:"+src, src)
				}
			}
			for _, group := range []struct {
				tok   string
				label string
				keys  []string
			}{
				{tok: "pid:host", label: "pid: host", keys: []string{"pid", "pid_mode"}},
				{tok: "ipc:host", label: "ipc: host", keys: []string{"ipc", "ipc_mode"}},
				{tok: "userns_mode:host", label: "userns_mode: host", keys: []string{"userns_mode", "userns"}},
				{tok: "network_mode:host", label: "network_mode: host", keys: []string{"network_mode"}},
				{tok: "cgroup:host", label: "cgroup: host", keys: []string{"cgroup", "cgroup_mode", "cgroupns", "cgroupns_mode"}},
				{tok: "uts:host", label: "uts: host", keys: []string{"uts", "uts_mode"}},
			} {
				if group.tok == "network_mode:host" && slices.Contains(req.offHost, svc.name) {
					continue
				}
				for _, key := range group.keys {
					if expandMode(yamlMapChildMerged(svc.node, key)) == "host" {
						emitSimple(capHostNamespace, scope, group.tok, group.label)
						break
					}
				}
			}
			for _, opt := range extractElevatedSecurityOpts(yamlMapChildMerged(svc.node, "security_opt"), req.env) {
				emitSimple(capSecurityOpt, scope, "security_opt:"+opt, opt)
			}
			for _, f := range extractElevatedJailAnnotations(scope, yamlMapChildMerged(svc.node, "annotations"), req.env) {
				emit(f)
			}
			for _, m := range extractServiceVolumeSources(yamlMapChildMerged(svc.node, "volumes"), req.env) {
				checkMountScoped(scope, m.source, m.forceBind, m.readOnly)
			}
			for _, ef := range extractServiceEnvFiles(yamlMapChildMerged(svc.node, "env_file")) {
				checkMountScoped(scope, ef, true, true)
			}
			for _, bp := range extractServiceBuildPaths(yamlMapChildMerged(svc.node, "build")) {
				checkMountScoped(scope, bp, true, true)
			}
		}

		for _, vol := range vols {
			if vol.node == nil || vol.node.Kind != yaml.MappingNode {
				continue
			}
			opts := yamlMapChildMerged(vol.node, "driver_opts")
			if opts == nil || opts.Kind != yaml.MappingNode {
				continue
			}
			devNode := yamlMapChildMerged(opts, "device")
			if devNode == nil || devNode.Tag == "!!null" {
				devNode = yamlMapChildMerged(opts, "source")
			}
			rawDevice := ""
			if devNode != nil && devNode.Tag != "!!null" {
				rawDevice = strings.TrimSpace(devNode.Value)
			}
			expandedDevice := expandStr(rawDevice)
			optO := expandMode(yamlMapChildMerged(opts, "o"))
			optType := expandMode(yamlMapChildMerged(opts, "type"))
			hasBindOpt := optType == "none" || optType == "bind"
			if !hasBindOpt && optO != "" {
				for _, part := range strings.Split(optO, ",") {
					p := strings.TrimSpace(part)
					if p == "bind" || p == "rbind" {
						hasBindOpt = true
						break
					}
				}
			}
			if rawDevice != "" && !hasBindOpt && (optType == "nfs" ||
				optType == "cifs" ||
				hasRemotePrefix(expandedDevice) ||
				strings.HasPrefix(expandedDevice, ":/") ||
				strings.HasPrefix(expandedDevice, "//")) {
				continue
			}
			checkMountWithFallback("vol:"+vol.name, rawDevice, vol.name, hasBindOpt, false)
		}

		if root != nil && root.Kind == yaml.MappingNode {
			for _, section := range []string{"secrets", "configs"} {
				for _, entry := range yamlMappingEntriesMerged(yamlMapChildMerged(root, section)) {
					if entry.node == nil || entry.node.Kind != yaml.MappingNode {
						continue
					}
					fileNode := yamlMapChildMerged(entry.node, "file")
					if fileNode != nil && fileNode.Tag != "!!null" && strings.TrimSpace(fileNode.Value) != "" {
						checkMountScoped(section+":"+entry.name, fileNode.Value, true, true)
					}
				}
			}
		}
	}

	if strings.TrimSpace(req.director) != "" {
		inspectDirectorElevated(req.director, req.env, checkMount, emit)
	}
	if strings.TrimSpace(req.makejail) != "" {
		emitSimple(capMakejail, "makejail", "makejail", "Makejail")
	}

	return capScanResult{
		findings:  findings,
		svcExec:   svcExec,
		svcHasCap: svcHasCap,
	}
}

type elevatedScanResult struct {
	tokens    []string
	scoped    []string
	svcExec   map[string]string
	svcHasCap map[string]bool
}

// elevatedCapabilities inspects a stack's compose, director, and Makejail specs
// against its resolved env for host-level access or unmanaged host bind-mounts
// outside configured AppData locations, FolderSets, /etc/localtime, and clean
// relative subpaths inside StackDir.
func elevatedCapabilities(spec elevatedSpec, cfg elevatedConfig) []string {
	return scanElevatedCapabilities(spec, cfg).tokens
}

func scanElevatedCapabilities(spec elevatedSpec, cfg elevatedConfig) elevatedScanResult {
	res := scanCapabilities(capScanRequest{
		compose:      spec.Compose,
		env:          spec.Env,
		director:     spec.Director,
		makejail:     spec.Makejail,
		stackDir:     spec.StackDir,
		allowedRoots: cfg.allowedRoots(),
	})
	seen := make(map[string]bool, len(res.findings))
	seenScoped := make(map[string]bool, len(res.findings))
	var tokens, scoped []string
	for _, f := range res.findings {
		if f.token != "" && !seen[f.token] {
			seen[f.token] = true
			tokens = append(tokens, f.token)
		}
		if f.scopedKey != "" && !seenScoped[f.scopedKey] {
			seenScoped[f.scopedKey] = true
			scoped = append(scoped, f.scopedKey)
		}
	}
	sort.Strings(tokens)
	sort.Strings(scoped)
	return elevatedScanResult{
		tokens:    tokens,
		scoped:    scoped,
		svcExec:   res.svcExec,
		svcHasCap: res.svcHasCap,
	}
}

func composeServiceExecSignature(svcNode *yaml.Node, env map[string]string) string {
	var parts []string
	for _, key := range []string{"image", "command", "entrypoint", "user"} {
		n := yamlMapChildMerged(svcNode, key)
		if n == nil || n.Tag == "!!null" {
			parts = append(parts, key+"=")
			continue
		}
		parts = append(parts, key+"="+yamlNodeExpandedText(n, env))
	}
	return strings.Join(parts, "\x00")
}

func yamlNodeExpandedText(n *yaml.Node, env map[string]string) string {
	n = yamlDeref(n)
	if n == nil || n.Tag == "!!null" {
		return ""
	}
	switch n.Kind {
	case yaml.ScalarNode:
		return strings.TrimSpace(expandComposeEnv(n.Value, env))
	case yaml.SequenceNode:
		items := make([]string, 0, len(n.Content))
		for _, c := range n.Content {
			items = append(items, yamlNodeExpandedText(c, env))
		}
		return "[" + strings.Join(items, "\x1f") + "]"
	default:
		b, err := yaml.Marshal(n)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(expandComposeEnv(string(b), env))
	}
}

func extractServiceEnvFiles(node *yaml.Node) []string {
	node = yamlDeref(node)
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	var out []string
	switch node.Kind {
	case yaml.ScalarNode:
		if p := strings.TrimSpace(node.Value); p != "" {
			out = append(out, p)
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			item = yamlDeref(item)
			if item == nil || item.Tag == "!!null" {
				continue
			}
			switch item.Kind {
			case yaml.ScalarNode:
				if p := strings.TrimSpace(item.Value); p != "" {
					out = append(out, p)
				}
			case yaml.MappingNode:
				if pn := yamlMapChildMerged(item, "path"); pn != nil && pn.Tag != "!!null" {
					if p := strings.TrimSpace(pn.Value); p != "" {
						out = append(out, p)
					}
				}
			}
		}
	}
	return out
}

func extractServiceBuildPaths(node *yaml.Node) []string {
	node = yamlDeref(node)
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	var out []string
	switch node.Kind {
	case yaml.ScalarNode:
		if p := strings.TrimSpace(node.Value); p != "" {
			out = append(out, p)
		}
	case yaml.MappingNode:
		if cn := yamlMapChildMerged(node, "context"); cn != nil && cn.Tag != "!!null" {
			if p := strings.TrimSpace(cn.Value); p != "" {
				out = append(out, p)
			}
		}
		if dn := yamlMapChildMerged(node, "dockerfile"); dn != nil && dn.Tag != "!!null" {
			if p := strings.TrimSpace(dn.Value); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// newElevatedCapabilities returns elevated capabilities, unmanaged mounts,
// mount mode upgrades (:ro -> :rw), Makejail edits, or execution-identity
// changes on elevated services present in next that were not authorized in prev.
func newElevatedCapabilities(prev, next elevatedSpec, cfg elevatedConfig) []string {
	oldScan := scanElevatedCapabilities(prev, cfg)
	newScan := scanElevatedCapabilities(next, cfg)
	if len(newScan.tokens) == 0 && len(newScan.scoped) == 0 {
		return nil
	}
	oldScoped := make(map[string]bool, len(oldScan.scoped))
	for _, s := range oldScan.scoped {
		oldScoped[s] = true
	}
	seenAdded := map[string]bool{}
	var added []string
	add := func(tok string) {
		if tok != "" && !seenAdded[tok] {
			seenAdded[tok] = true
			added = append(added, tok)
		}
	}
	newFlat := map[string]bool{}
	for _, c := range newScan.tokens {
		if !slices.Contains(oldScan.tokens, c) {
			newFlat[c] = true
			add(c)
		}
	}
	for _, sc := range newScan.scoped {
		if oldScoped[sc] {
			continue
		}
		// Downgrading an existing :rw bind mount to :ro on the same scope is not an escalation.
		if strings.HasSuffix(sc, ":ro") && oldScoped[strings.TrimSuffix(sc, ":ro")+":rw"] {
			continue
		}
		if _, tok, hasPipe := strings.Cut(sc, "|"); hasPipe {
			baseTok := strings.TrimSuffix(strings.TrimSuffix(tok, ":rw"), ":ro")
			if newFlat[tok] || newFlat[baseTok] {
				continue
			}
		}
		add(sc)
	}
	if strings.TrimSpace(next.Makejail) != "" && strings.TrimSpace(next.Makejail) != strings.TrimSpace(prev.Makejail) {
		add("makejail:modified")
	}
	for scope := range newScan.svcHasCap {
		if oldSig, had := oldScan.svcExec[scope]; had && oldSig != newScan.svcExec[scope] {
			add(scope + ":exec_changed")
		}
	}
	sort.Strings(added)
	return added
}

type volumeSource struct {
	source    string
	forceBind bool
	readOnly  bool
}

func extractServiceVolumeSources(volNode *yaml.Node, env map[string]string) []volumeSource {
	volNode = yamlDeref(volNode)
	if volNode == nil || volNode.Kind != yaml.SequenceNode {
		return nil
	}
	var out []volumeSource
	for _, item := range volNode.Content {
		item = yamlDeref(item)
		if item == nil {
			continue
		}
		switch item.Kind {
		case yaml.ScalarNode:
			s := strings.TrimSpace(item.Value)
			if s == "" || hasRemotePrefix(s) {
				continue
			}
			src, ro, ok := splitShortVolumeSpec(s)
			if !ok {
				expanded := strings.TrimSpace(expandComposeEnv(s, env))
				if expanded == "" || hasRemotePrefix(expanded) {
					continue
				}
				src, ro, ok = splitShortVolumeSpec(expanded)
				if !ok {
					continue
				}
			}
			out = append(out, volumeSource{source: src, readOnly: ro})
		case yaml.MappingNode:
			typeNode := yamlMapChildMerged(item, "type")
			volType := ""
			if typeNode != nil && typeNode.Tag != "!!null" {
				volType = strings.ToLower(stripOuterQuotes(expandComposeEnv(typeNode.Value, env)))
			}
			if volType != "" && volType != "bind" {
				continue
			}
			srcNode := yamlMapChildMerged(item, "source")
			src := ""
			if srcNode != nil && srcNode.Tag != "!!null" {
				src = strings.TrimSpace(srcNode.Value)
			}
			ro := false
			if roNode := yamlMapChildMerged(item, "read_only"); roNode != nil && roNode.Tag != "!!null" {
				if roNode.Kind == yaml.ScalarNode {
					ro = isTruthyYamlBool(expandComposeEnv(roNode.Value, env))
				} else {
					var roVal any
					if roNode.Decode(&roVal) == nil {
						ro = isTruthyYamlBool(roVal)
					}
				}
			}
			if src != "" || volType == "bind" {
				out = append(out, volumeSource{source: src, forceBind: volType == "bind", readOnly: ro})
			}
		}
	}
	return out
}

func splitShortVolumeSpec(s string) (src string, readOnly bool, ok bool) {
	depth := 0
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ':':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	if len(parts) < 2 || parts[0] == "" {
		return "", false, false
	}
	if len(parts) >= 3 {
		for _, opt := range strings.Split(parts[2], ",") {
			switch strings.ToLower(strings.TrimSpace(opt)) {
			case "ro", "readonly":
				readOnly = true
			}
		}
	}
	return parts[0], readOnly, true
}

func splitShortVolumeSource(s string) (string, bool) {
	src, _, ok := splitShortVolumeSpec(s)
	return src, ok
}

func extractElevatedSecurityOpts(secNode *yaml.Node, env map[string]string) []string {
	secNode = yamlDeref(secNode)
	if secNode == nil || secNode.Kind != yaml.SequenceNode {
		return nil
	}
	var out []string
	for _, item := range secNode.Content {
		item = yamlDeref(item)
		if item == nil {
			continue
		}
		raw := strings.ToLower(stripOuterQuotes(expandComposeEnv(item.Value, env)))
		if raw == "" {
			continue
		}
		key, val, ok := cutOptionPair(raw)
		if !ok {
			continue
		}
		switch key {
		case "seccomp", "apparmor", "systempaths":
			if val == "unconfined" {
				out = append(out, key+"="+val)
			}
		case "label":
			if val == "disable" {
				out = append(out, key+"="+val)
			}
		case "unmask":
			if val != "" {
				out = append(out, key+"="+val)
			}
		}
	}
	return out
}

func cutOptionPair(s string) (key, val string, ok bool) {
	eq := strings.IndexByte(s, '=')
	colon := strings.IndexByte(s, ':')
	sep := -1
	if eq >= 0 && (colon < 0 || eq < colon) {
		sep = eq
	} else if colon >= 0 {
		sep = colon
	}
	if sep < 0 {
		return "", "", false
	}
	return strings.TrimSpace(stripOuterQuotes(s[:sep])), strings.TrimSpace(stripOuterQuotes(s[sep+1:])), true
}

func isAllowedHostPath(hostPath string, allowedRoots []string) bool {
	if !isWithinAllowedPath(hostPath, allowedRoots) {
		return false
	}
	norm := normalizePosixPath(hostPath)
	realPath, ok := evalNearestSymlinks(norm)
	if !ok {
		return true
	}
	if norm == "/etc/localtime" {
		return realPath == "/etc/localtime" || strings.HasPrefix(realPath, "/usr/share/zoneinfo/")
	}
	realRoots := resolveExistingRoots(allowedRoots)
	return isWithinAllowedPath(realPath, realRoots)
}

func isSafeRelativeStackPath(norm, stackDir string, allowedRoots []string) bool {
	if norm == "" || norm == "." || norm == ".." || strings.HasPrefix(norm, "../") {
		return false
	}
	cleanStack := filepath.Clean(stackDir)
	if cleanStack == "" || cleanStack == "." || cleanStack == "/" {
		return false
	}
	firstSeg, _, _ := strings.Cut(norm, "/")
	if stackControlNames[strings.ToLower(firstSeg)] || stackControlNames[strings.ToLower(filepath.Base(norm))] {
		return false
	}
	joined := filepath.Clean(filepath.Join(cleanStack, norm))
	if !strings.HasPrefix(joined, cleanStack+"/") {
		return false
	}
	if realJoined, ok := evalNearestSymlinks(joined); ok {
		if realStack, ok := evalNearestSymlinks(cleanStack); ok {
			if strings.HasPrefix(realJoined, realStack+"/") {
				return true
			}
			return isWithinAllowedPath(realJoined, resolveExistingRoots(allowedRoots))
		}
		return false
	}
	return true
}

func resolveExistingRoots(roots []string) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		norm := normalizePosixPath(r)
		if norm == "" || norm == "/" {
			continue
		}
		if realRoot, ok := evalNearestSymlinks(norm); ok {
			out = append(out, realRoot)
		} else {
			out = append(out, norm)
		}
	}
	return out
}

// evalNearestSymlinks resolves symlinks for p, or for the deepest existing
// ancestor of p with the remaining relative suffix reattached. Returns false
// when p and its ancestors do not exist on disk.
func evalNearestSymlinks(p string) (string, bool) {
	cur := filepath.Clean(p)
	var tail []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			realCur, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", false
			}
			for i := len(tail) - 1; i >= 0; i-- {
				realCur = filepath.Join(realCur, tail[i])
			}
			return filepath.Clean(realCur), true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func extractElevatedJailAnnotations(scope string, annNode *yaml.Node, env map[string]string) []capFinding {
	annNode = yamlDeref(annNode)
	if annNode == nil {
		return nil
	}
	var out []capFinding
	checkEntry := func(rawKey, rawVal string) {
		k := stripOuterQuotes(expandComposeEnv(rawKey, env))
		v := strings.ToLower(stripOuterQuotes(expandComposeEnv(rawVal, env)))
		if !strings.HasPrefix(k, "org.freebsd.jail.") {
			return
		}
		short := strings.TrimPrefix(k, "org.freebsd.jail.")
		switch short {
		case "vnet":
			switch v {
			case "", "new", "true", "1", "yes", "on":
			case "inherit", "false", "0", "no", "off":
				out = append(out, capFinding{kind: capHostNamespace, scope: scope, token: "network_mode:host", labelValue: "network_mode: host"})
			default:
				out = append(out, capFinding{kind: capJailAnnotation, scope: scope, token: "jail_option:vnet=" + v, labelValue: k + "=" + v})
			}
		case "enforce_statfs":
			if v != "2" {
				out = append(out, capFinding{kind: capJailAnnotation, scope: scope, token: "jail_option:enforce_statfs=" + v, labelValue: k + "=" + v})
			}
		case "devfs_ruleset":
			if v != "" {
				out = append(out, capFinding{kind: capJailAnnotation, scope: scope, token: "jail_option:devfs_ruleset=" + v, labelValue: k + "=" + v})
			}
		default:
			if v != "false" && v != "0" && v != "no" && v != "off" {
				out = append(out, capFinding{kind: capJailAnnotation, scope: scope, token: "jail_option:" + short, labelValue: k, cliExempt: short == "allow.mlock"})
			}
		}
	}
	switch annNode.Kind {
	case yaml.SequenceNode:
		for _, item := range annNode.Content {
			item = yamlDeref(item)
			if item == nil {
				continue
			}
			s := strings.TrimSpace(expandComposeEnv(item.Value, env))
			if s == "" {
				continue
			}
			if key, val, ok := cutOptionPair(s); ok {
				checkEntry(key, val)
			} else {
				checkEntry(s, "true")
			}
		}
	case yaml.MappingNode:
		for _, e := range yamlMappingEntriesMerged(annNode) {
			val := ""
			if e.node != nil && e.node.Tag != "!!null" {
				val = e.node.Value
			}
			checkEntry(e.name, val)
		}
	}
	return out
}

var elevatedDirectorHostOptions = map[string]bool{
	"device":   true,
	"fstab":    true,
	"template": true,
	"alias":    true,
	"copydir":  true,
	"file":     true,
	"zfs":      true,
}

func inspectDirectorOptions(root *yaml.Node, env map[string]string, emit func(capFinding)) {
	checkOptions := func(scope string, opts *yaml.Node) {
		opts = yamlDeref(opts)
		if opts == nil || opts.Kind != yaml.SequenceNode {
			return
		}
		for _, item := range opts.Content {
			item = yamlDeref(item)
			if item == nil {
				continue
			}
			var key, val string
			switch item.Kind {
			case yaml.ScalarNode:
				s := strings.TrimSpace(expandComposeEnv(item.Value, env))
				if k, v, ok := strings.Cut(s, "="); ok {
					key, val = strings.TrimSpace(k), strings.TrimSpace(v)
				} else {
					key = s
				}
			case yaml.MappingNode:
				if len(item.Content) >= 2 {
					key = strings.TrimSpace(expandComposeEnv(item.Content[0].Value, env))
					if item.Content[1].Tag != "!!null" {
						val = strings.TrimSpace(expandComposeEnv(item.Content[1].Value, env))
					}
				}
			}
			if key == "" {
				continue
			}
			lowKey := strings.ToLower(stripOuterQuotes(key))
			lowVal := strings.ToLower(stripOuterQuotes(val))
			switch {
			case lowKey == "ip4_inherit" || lowKey == "ip6_inherit":
				if lowVal != "false" && lowVal != "0" && lowVal != "no" && lowVal != "off" {
					emit(capFinding{kind: capHostNamespace, scope: scope, token: "network_mode:host", labelValue: "network_mode: host"})
				}
			case lowKey == "enforce_statfs":
				if lowVal != "2" {
					emit(capFinding{kind: capJailAnnotation, scope: scope, token: "jail_option:enforce_statfs=" + lowVal, labelValue: "enforce_statfs=" + lowVal})
				}
			case lowKey == "devfs_ruleset":
				if lowVal != "" {
					emit(capFinding{kind: capJailAnnotation, scope: scope, token: "jail_option:devfs_ruleset=" + lowVal, labelValue: "devfs_ruleset=" + lowVal})
				}
			case strings.HasPrefix(lowKey, "allow."):
				if lowVal != "false" && lowVal != "0" && lowVal != "no" && lowVal != "off" {
					emit(capFinding{kind: capJailAnnotation, scope: scope, token: "jail_option:" + lowKey, labelValue: lowKey, cliExempt: lowKey == "allow.mlock"})
				}
			case elevatedDirectorHostOptions[lowKey]:
				optScope := scope
				if val != "" {
					optScope = scope + ":" + val
				}
				emit(capFinding{kind: capDirectorOption, scope: optScope, token: "director_option:" + lowKey, labelValue: lowKey})
			}
		}
	}

	checkOptions("director", yamlMapChildMerged(root, "options"))
	for _, svc := range yamlMappingEntriesMerged(yamlMapChildMerged(root, "services")) {
		if svc.node != nil && svc.node.Kind == yaml.MappingNode {
			svcScope := "director:" + svc.name
			checkOptions(svcScope, yamlMapChildMerged(svc.node, "options"))
			if mj := yamlMapChildMerged(svc.node, "makejail"); mj != nil && mj.Tag != "!!null" {
				if mjVal := strings.TrimSpace(expandComposeEnv(mj.Value, env)); mjVal != "" {
					emit(capFinding{kind: capDirectorMakejail, scope: svcScope + ":" + mjVal, token: "director_makejail:" + svc.name, labelValue: svc.name})
				}
			}
		}
	}
}

func inspectDirectorElevated(directorYML string, env map[string]string, checkMount func(string, bool), emit func(capFinding)) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(directorYML), &doc); err != nil || len(doc.Content) == 0 {
		return
	}
	root := yamlDeref(doc.Content[0])
	if root == nil || root.Kind != yaml.MappingNode {
		return
	}
	inspectDirectorOptions(root, env, emit)
	for _, vol := range yamlMappingEntriesMerged(yamlMapChildMerged(root, "volumes")) {
		if vol.node == nil || vol.node.Kind != yaml.MappingNode {
			continue
		}
		dev := yamlMapChildMerged(vol.node, "device")
		if dev == nil || dev.Tag == "!!null" {
			dev = yamlMapChildMerged(vol.node, "source")
		}
		if dev != nil && dev.Tag != "!!null" {
			checkMount(dev.Value, false)
		}
	}
	for _, svc := range yamlMappingEntriesMerged(yamlMapChildMerged(root, "services")) {
		if svc.node == nil || svc.node.Kind != yaml.MappingNode {
			continue
		}
		vols := yamlMapChildMerged(svc.node, "volumes")
		if vols == nil || vols.Kind != yaml.SequenceNode {
			continue
		}
		for _, item := range vols.Content {
			item = yamlDeref(item)
			if item == nil {
				continue
			}
			var src string
			switch item.Kind {
			case yaml.ScalarNode:
				var ok bool
				src, ok = splitShortVolumeSource(item.Value)
				if !ok {
					src, _ = splitShortVolumeSource(expandComposeEnv(item.Value, env))
				}
			case yaml.MappingNode:
				if len(item.Content) >= 2 {
					src = strings.TrimSpace(item.Content[0].Value)
				}
			}
			expanded := strings.TrimSpace(expandComposeEnv(src, env))
			if strings.HasPrefix(expanded, "/") || strings.HasPrefix(expanded, "./") ||
				strings.HasPrefix(expanded, "../") || strings.HasPrefix(expanded, "~/") ||
				hasDotDotSegment(src) || hasDotDotSegment(expanded) {
				checkMount(src, false)
			}
		}
	}
}
