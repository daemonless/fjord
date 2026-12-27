package main

import (
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/daemonless/fjord/pkg/manifest"
)

type capabilityCheckInput struct {
	Compose          string
	Choices          []manifest.Choice
	Picks            map[string]string
	Variables        []manifest.Var
	Values           map[string]string
	Paths            map[string][]string
	UserVars         map[string]bool
	AppDataLocations []string
	StorageBase      string
	AllowedRoots     []string
	FolderSets       []FolderSet
	// OffHost lists services the install puts on a network of their own, so a
	// network_mode: host in the compose is not what they get.
	OffHost []string
}

var (
	capVarRefRe      = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)
	capExactVarRe    = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}(.*)$`)
	capPlaceholderRe = regexp.MustCompile(`^\{\{\s*(?:appdata|base)\s*\}\}(?:/|$)`)
	capTplBaseRe     = regexp.MustCompile(`\{\{\s*(?:appdata|base)\s*\}\}`)
	capTplStackRe    = regexp.MustCompile(`\{\{\s*stack\s*\}\}`)
)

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

func yamlMapChild(m *yaml.Node, key string) *yaml.Node {
	m = yamlDeref(m)
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return yamlDeref(m.Content[i+1])
		}
	}
	return nil
}

func yamlMappingEntries(m *yaml.Node) []namedYamlNode {
	m = yamlDeref(m)
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	out := make([]namedYamlNode, 0, len(m.Content)/2)
	for i := 0; i+1 < len(m.Content); i += 2 {
		out = append(out, namedYamlNode{
			name: m.Content[i].Value,
			node: yamlDeref(m.Content[i+1]),
		})
	}
	return out
}

func collectComposeNodes(composeText string, choices []manifest.Choice, picks map[string]string) ([]namedYamlNode, []namedYamlNode) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(composeText), &doc); err != nil || len(doc.Content) == 0 {
		return nil, nil
	}
	root := yamlDeref(doc.Content[0])
	if root == nil || root.Kind != yaml.MappingNode {
		return nil, nil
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
	return svcs, vols
}

func userChose(varName, inlineDef string, varDefaults, values map[string]string, paths map[string][]string, userVars map[string]bool) bool {
	if userVars[varName] {
		return true
	}
	catalog := varDefaults[varName]
	if catalog == "" {
		catalog = inlineDef
	}
	catalog = strings.TrimSpace(catalog)
	var pathList []string
	for _, p := range paths[varName] {
		if tp := strings.TrimSpace(p); tp != "" {
			pathList = append(pathList, tp)
		}
	}
	if len(pathList) > 0 {
		for _, p := range pathList {
			if p != catalog {
				return true
			}
		}
		return false
	}
	val, ok := values[varName]
	if !ok {
		return false
	}
	return strings.TrimSpace(val) != catalog
}

func hasRemotePrefix(s string) bool {
	return len(s) >= 6 && (strings.EqualFold(s[:6], "nfs://") || strings.EqualFold(s[:6], "smb://"))
}

func expandVolumeSources(rawSource string, varDefaults, values map[string]string, paths map[string][]string, userVars, zfsVars map[string]bool) []string {
	trimmed := strings.TrimSpace(rawSource)
	if trimmed == "" {
		return nil
	}

	literal := capVarRefRe.ReplaceAllString(trimmed, "x")
	matches := capVarRefRe.FindAllStringSubmatch(trimmed, -1)
	if len(matches) > 0 && !hasDotDotSegment(literal) {
		allUser := true
		for _, m := range matches {
			if !userChose(m[1], m[2], varDefaults, values, paths, userVars) {
				allUser = false
				break
			}
		}
		if allUser {
			return nil
		}
	}

	lookupVal := func(varName, inlineDef string) string {
		var val string
		if v, ok := values[varName]; ok {
			val = v
		} else if v, ok := varDefaults[varName]; ok {
			val = v
		} else {
			val = inlineDef
		}
		return strings.TrimSpace(val)
	}

	if m := capExactVarRe.FindStringSubmatch(trimmed); m != nil {
		varName, inlineDef, suffix := m[1], m[2], m[3]
		var pathList []string
		for _, p := range paths[varName] {
			if tp := strings.TrimSpace(p); tp != "" {
				pathList = append(pathList, tp)
			}
		}
		if len(pathList) > 0 {
			out := make([]string, 0, len(pathList))
			for _, p := range pathList {
				out = append(out, p+suffix)
			}
			return out
		}
		val := lookupVal(varName, inlineDef)
		if zfsVars[varName] {
			if !strings.HasPrefix(val, "/") &&
				!strings.HasPrefix(val, ".") &&
				!strings.HasPrefix(val, "~") &&
				!hasDotDotSegment(val) &&
				!hasDotDotSegment(suffix) {
				return nil
			}
		}
		if val != "" {
			return []string{val + suffix}
		}
		if suffix != "" && (strings.HasPrefix(suffix, "/") || hasDotDotSegment(suffix)) {
			return []string{suffix}
		}
		return nil
	}

	touchesZfs := false
	resolved := capVarRefRe.ReplaceAllStringFunc(trimmed, func(sub string) string {
		m := capVarRefRe.FindStringSubmatch(sub)
		if m == nil {
			return sub
		}
		varName, inlineDef := m[1], m[2]
		if zfsVars[varName] {
			touchesZfs = true
		}
		for _, p := range paths[varName] {
			if tp := strings.TrimSpace(p); tp != "" {
				return tp
			}
		}
		return lookupVal(varName, inlineDef)
	})
	if touchesZfs &&
		!strings.HasPrefix(resolved, "/") &&
		!strings.HasPrefix(resolved, ".") &&
		!strings.HasPrefix(resolved, "~") &&
		!hasDotDotSegment(resolved) {
		return nil
	}
	if resolved != "" {
		return []string{resolved}
	}
	return nil
}

func extractVolumeRawSources(volNode *yaml.Node) []string {
	volNode = yamlDeref(volNode)
	if volNode == nil || volNode.Kind != yaml.SequenceNode {
		return nil
	}
	var out []string
	for _, item := range volNode.Content {
		item = yamlDeref(item)
		if item == nil {
			continue
		}
		if item.Kind == yaml.ScalarNode {
			s := strings.TrimSpace(item.Value)
			if s == "" || hasRemotePrefix(s) {
				continue
			}
			depth := 0
			colonIdx := -1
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
						colonIdx = i
					}
				}
				if colonIdx >= 0 {
					break
				}
			}
			if colonIdx <= 0 {
				continue
			}
			out = append(out, strings.TrimSpace(s[:colonIdx]))
		} else if item.Kind == yaml.MappingNode {
			var obj struct {
				Type   string `yaml:"type"`
				Source string `yaml:"source"`
			}
			if item.Decode(&obj) == nil {
				if obj.Type != "" && obj.Type != "bind" {
					continue
				}
				if src := strings.TrimSpace(obj.Source); src != "" {
					out = append(out, src)
				}
			}
		}
	}
	return out
}

func cleanYamlMode(n *yaml.Node) string {
	if n == nil || n.Tag == "!!null" {
		return ""
	}
	return strings.ToLower(stripOuterQuotes(n.Value))
}

func extractJailAnnotations(annNode *yaml.Node) []string {
	annNode = yamlDeref(annNode)
	if annNode == nil {
		return nil
	}
	var out []string
	checkEntry := func(rawKey, rawVal string) {
		k := stripOuterQuotes(rawKey)
		v := strings.ToLower(stripOuterQuotes(rawVal))
		if strings.HasPrefix(k, "org.freebsd.jail.") &&
			k != "org.freebsd.jail.vnet" &&
			k != "org.freebsd.jail.allow.mlock" &&
			v != "false" && v != "0" && v != "no" && v != "off" {
			out = append(out, k)
		}
	}
	switch annNode.Kind {
	case yaml.SequenceNode:
		for _, item := range annNode.Content {
			item = yamlDeref(item)
			if item == nil {
				continue
			}
			s := strings.TrimSpace(item.Value)
			if s == "" {
				continue
			}
			eq := strings.IndexByte(s, '=')
			colon := strings.IndexByte(s, ':')
			sep := -1
			if eq >= 0 && (colon < 0 || eq < colon) {
				sep = eq
			} else if colon >= 0 {
				sep = colon
			}
			if sep >= 0 {
				checkEntry(s[:sep], s[sep+1:])
			} else {
				checkEntry(s, "true")
			}
		}
	case yaml.MappingNode:
		for _, e := range yamlMappingEntries(annNode) {
			val := ""
			if e.node != nil && e.node.Tag != "!!null" {
				val = e.node.Value
			}
			checkEntry(e.name, val)
		}
	}
	return out
}

// detectHostCapabilities inspects a catalog app's compose (plus active choice
// services and top-level volumes) for elevated host capabilities: privileged,
// cap_add, devices, host namespaces (pid, ipc, userns_mode, network_mode),
// FreeBSD jail annotations, or bind mounts outside configured App data
// locations, folder sets, and /etc/localtime.
func detectHostCapabilities(input capabilityCheckInput) []string {
	svcs, vols := collectComposeNodes(input.Compose, input.Choices, input.Picks)
	if len(svcs) == 0 && len(vols) == 0 {
		return nil
	}

	varDefaults := map[string]string{}
	zfsVars := map[string]bool{}
	for _, v := range input.Variables {
		if v.Name == "" {
			continue
		}
		varDefaults[v.Name] = v.Default
		if v.Type == "zfs_dataset" {
			zfsVars[v.Name] = true
		}
	}
	values := input.Values
	if values == nil {
		values = map[string]string{}
	}

	allowedRoots := make([]string, 0, len(input.AllowedRoots)+len(input.AppDataLocations)+1)
	allowedRoots = append(allowedRoots, input.AllowedRoots...)
	if input.StorageBase != "" {
		allowedRoots = append(allowedRoots, input.StorageBase)
	}
	allowedRoots = append(allowedRoots, input.AppDataLocations...)
	for _, fs := range input.FolderSets {
		allowedRoots = append(allowedRoots, fs.Folders...)
	}

	baseCand := input.StorageBase
	if baseCand == "" && len(input.AppDataLocations) > 0 {
		baseCand = input.AppDataLocations[0]
	}
	if baseCand == "" {
		baseCand = "/containers"
	}
	effectiveBase := normalizePosixPath(baseCand)
	if effectiveBase == "" {
		effectiveBase = "/containers"
	}

	var found []string
	seen := map[string]bool{}
	add := func(item string) {
		if !seen[item] {
			seen[item] = true
			found = append(found, item)
		}
	}

	checkResolvedMount := func(rawSource, rawExpanded string, forceBind bool) {
		trimmed := strings.TrimSpace(rawExpanded)
		if trimmed == "" || hasRemotePrefix(trimmed) {
			return
		}
		hasTraversal := hasDotDotSegment(rawSource) || hasDotDotSegment(trimmed)
		if !hasTraversal && capPlaceholderRe.MatchString(trimmed) {
			return
		}
		src := capTplBaseRe.ReplaceAllString(trimmed, effectiveBase)
		src = capTplStackRe.ReplaceAllString(src, "stack")
		isHostBind := forceBind ||
			strings.HasPrefix(src, "/") ||
			strings.HasPrefix(src, "./") ||
			strings.HasPrefix(src, "../") ||
			strings.HasPrefix(src, "~/") ||
			src == "." ||
			src == ".." ||
			src == "~" ||
			hasDotDotSegment(src)
		if !isHostBind {
			return
		}
		if hasTraversal || hasDotDotSegment(src) || !isWithinAllowedPath(src, allowedRoots) {
			add("bind mount " + normalizePosixPath(src))
		}
	}

	for _, svc := range svcs {
		if svc.node == nil || svc.node.Kind != yaml.MappingNode {
			continue
		}
		if privNode := yamlMapChild(svc.node, "privileged"); privNode != nil {
			var privVal any
			if privNode.Decode(&privVal) == nil && isTruthyYamlBool(privVal) {
				add("privileged: true")
			}
		}

		if capNode := yamlMapChild(svc.node, "cap_add"); capNode != nil && capNode.Kind == yaml.SequenceNode {
			var caps []string
			for _, item := range capNode.Content {
				item = yamlDeref(item)
				if item == nil {
					continue
				}
				if s := strings.TrimSpace(item.Value); s != "" {
					caps = append(caps, s)
				}
			}
			if len(caps) > 0 {
				add("cap_add (" + strings.Join(caps, ", ") + ")")
			}
		}

		if devNode := yamlMapChild(svc.node, "devices"); devNode != nil && devNode.Kind == yaml.SequenceNode {
			var devs []string
			for _, item := range devNode.Content {
				item = yamlDeref(item)
				if item == nil {
					continue
				}
				s := strings.TrimSpace(item.Value)
				if s == "" {
					continue
				}
				src, _, _ := strings.Cut(s, ":")
				src = strings.TrimSpace(src)
				if src == "" {
					src = s
				}
				devs = append(devs, src)
			}
			if len(devs) > 0 {
				add("devices (" + strings.Join(devs, ", ") + ")")
			}
		}

		pidNode := yamlMapChild(svc.node, "pid")
		if pidNode == nil || pidNode.Tag == "!!null" {
			pidNode = yamlMapChild(svc.node, "pid_mode")
		}
		if cleanYamlMode(pidNode) == "host" {
			add("pid: host")
		}

		ipcNode := yamlMapChild(svc.node, "ipc")
		if ipcNode == nil || ipcNode.Tag == "!!null" {
			ipcNode = yamlMapChild(svc.node, "ipc_mode")
		}
		if cleanYamlMode(ipcNode) == "host" {
			add("ipc: host")
		}

		if cleanYamlMode(yamlMapChild(svc.node, "userns_mode")) == "host" {
			add("userns_mode: host")
		}

		if cleanYamlMode(yamlMapChild(svc.node, "network_mode")) == "host" && !slices.Contains(input.OffHost, svc.name) {
			add("network_mode: host")
		}

		if jailAnns := extractJailAnnotations(yamlMapChild(svc.node, "annotations")); len(jailAnns) > 0 {
			add("annotations (" + strings.Join(jailAnns, ", ") + ")")
		}

		for _, rawSource := range extractVolumeRawSources(yamlMapChild(svc.node, "volumes")) {
			for _, rawExpanded := range expandVolumeSources(rawSource, varDefaults, values, input.Paths, input.UserVars, zfsVars) {
				checkResolvedMount(rawSource, rawExpanded, false)
			}
		}
	}

	for _, vol := range vols {
		if vol.node == nil || vol.node.Kind != yaml.MappingNode {
			continue
		}
		opts := yamlMapChild(vol.node, "driver_opts")
		if opts == nil || opts.Kind != yaml.MappingNode {
			continue
		}
		devNode := yamlMapChild(opts, "device")
		if devNode == nil || devNode.Tag == "!!null" {
			devNode = yamlMapChild(opts, "source")
		}
		rawDevice := ""
		if devNode != nil && devNode.Tag != "!!null" {
			rawDevice = strings.TrimSpace(devNode.Value)
		}
		optO := cleanYamlMode(yamlMapChild(opts, "o"))
		optType := cleanYamlMode(yamlMapChild(opts, "type"))
		hasBindOpt := optType == "none" || optType == "bind"
		if !hasBindOpt && optO != "" {
			for _, part := range strings.Split(optO, ",") {
				if strings.TrimSpace(part) == "bind" {
					hasBindOpt = true
					break
				}
			}
		}
		if rawDevice != "" {
			if !hasBindOpt && (optType == "nfs" ||
				optType == "cifs" ||
				hasRemotePrefix(rawDevice) ||
				strings.HasPrefix(rawDevice, ":/") ||
				strings.HasPrefix(rawDevice, "//")) {
				continue
			}
			expanded := expandVolumeSources(rawDevice, varDefaults, values, input.Paths, input.UserVars, zfsVars)
			if len(expanded) == 0 && hasBindOpt {
				add("bind mount " + vol.name)
			}
			for _, rawExpanded := range expanded {
				checkResolvedMount(rawDevice, rawExpanded, hasBindOpt)
			}
		} else if hasBindOpt {
			add("bind mount " + vol.name)
		}
	}

	return found
}
