package main

import (
	"regexp"
	"slices"
	"strings"

	"github.com/daemonless/fjord/pkg/manifest"
)

type capabilityCheckInput struct {
	Compose          string
	Director         string
	Makejail         string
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
	capVarRefRe      = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(?::-|-|:=|=|:\+|\+|:\?|\?)([^}]*))?\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
	capExactVarRe    = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(?::-|-|:=|=|:\+|\+|:\?|\?)([^}]*))?\}(.*)$`)
	capPlaceholderRe = regexp.MustCompile(`^\{\{\s*(?:appdata|base)\s*\}\}(?:/|$)`)
	capTplBaseRe     = regexp.MustCompile(`\{\{\s*(?:appdata|base)\s*\}\}`)
	capTplStackRe    = regexp.MustCompile(`\{\{\s*stack\s*\}\}`)
)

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

func hasNestedBraces(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '{' {
			depth++
			if depth > 1 {
				return true
			}
		} else if s[i] == '}' && depth > 0 {
			depth--
		}
	}
	return false
}

func resolveCLIPlaceholders(rawSource, candidate, effectiveBase string) (string, bool) {
	trimmed := strings.TrimSpace(candidate)
	if trimmed == "" || hasRemotePrefix(trimmed) {
		return "", false
	}
	hasTraversal := hasDotDotSegment(rawSource) || hasDotDotSegment(trimmed)
	if !hasTraversal && capPlaceholderRe.MatchString(trimmed) {
		return "", true
	}
	src := capTplBaseRe.ReplaceAllString(trimmed, effectiveBase)
	src = capTplStackRe.ReplaceAllString(src, "stack")
	return src, false
}

func expandCLIMountSources(rawSource string, effectiveEnv, varDefaults, values map[string]string, paths map[string][]string, userVars, zfsVars map[string]bool, effectiveBase string) ([]string, bool) {
	trimmed := strings.TrimSpace(rawSource)
	if trimmed == "" {
		return nil, false
	}

	safeTrimmed := strings.ReplaceAll(trimmed, "$$", dollarPlaceholder)
	matches := capVarRefRe.FindAllStringSubmatch(safeTrimmed, -1)
	if !hasNestedBraces(safeTrimmed) && len(matches) > 0 {
		literal := capVarRefRe.ReplaceAllString(safeTrimmed, "x")
		if !hasDotDotSegment(literal) {
			allUser := true
			for _, m := range matches {
				varName, inlineDef := m[1], m[2]
				if varName == "" {
					varName = m[3]
				}
				if !userChose(varName, inlineDef, varDefaults, values, paths, userVars) {
					allUser = false
					break
				}
			}
			if allUser {
				return nil, true
			}
		}
	}

	if m := capExactVarRe.FindStringSubmatch(trimmed); m != nil {
		varName, suffix := m[1], m[3]
		var pathList []string
		for _, p := range paths[varName] {
			if tp := strings.TrimSpace(p); tp != "" {
				pathList = append(pathList, tp)
			}
		}
		if len(pathList) > 0 {
			expSuffix := expandComposeEnv(suffix, effectiveEnv)
			var out []string
			sawPlaceholderExempt := false
			for _, p := range pathList {
				cand := expandComposeEnv(p, effectiveEnv) + expSuffix
				src, exempt := resolveCLIPlaceholders(trimmed, cand, effectiveBase)
				if exempt {
					sawPlaceholderExempt = true
					continue
				}
				if src != "" {
					out = append(out, src)
				}
			}
			if len(out) == 0 && sawPlaceholderExempt {
				return nil, true
			}
			return out, false
		}
	}

	touchesZfs := false
	for _, m := range matches {
		varName := m[1]
		if varName == "" {
			varName = m[3]
		}
		if zfsVars[varName] {
			touchesZfs = true
			break
		}
	}
	resolved := strings.TrimSpace(expandComposeEnv(trimmed, effectiveEnv))
	if touchesZfs &&
		!strings.HasPrefix(resolved, "/") &&
		!strings.HasPrefix(resolved, ".") &&
		!strings.HasPrefix(resolved, "~") &&
		!hasDotDotSegment(resolved) &&
		!hasDotDotSegment(trimmed) {
		return nil, true
	}
	if resolved == "" {
		return nil, false
	}
	src, exempt := resolveCLIPlaceholders(trimmed, resolved, effectiveBase)
	if exempt {
		return nil, true
	}
	if src == "" {
		return nil, false
	}
	return []string{src}, false
}

// detectHostCapabilities inspects a catalog app's compose (plus active choice
// services, top-level volumes/secrets/configs, and optional AppJail director /
// Makejail specs) using the shared capability scanner and formats findings as
// human-readable CLI/wizard labels.
func detectHostCapabilities(input capabilityCheckInput) []string {
	varDefaults := map[string]string{}
	zfsVars := map[string]bool{}
	effectiveEnv := map[string]string{}
	for _, v := range input.Variables {
		if v.Name == "" {
			continue
		}
		varDefaults[v.Name] = v.Default
		if v.Default != "" {
			effectiveEnv[v.Name] = v.Default
		}
		if v.Type == "zfs_dataset" {
			zfsVars[v.Name] = true
		}
	}
	values := input.Values
	if values == nil {
		values = map[string]string{}
	}
	for k, v := range values {
		effectiveEnv[k] = v
	}
	for k, list := range input.Paths {
		if _, hasVal := values[k]; hasVal {
			continue
		}
		for _, p := range list {
			if tp := strings.TrimSpace(p); tp != "" {
				effectiveEnv[k] = tp
				break
			}
		}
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

	res := scanCapabilities(capScanRequest{
		compose:      input.Compose,
		choices:      input.Choices,
		picks:        input.Picks,
		env:          effectiveEnv,
		director:     input.Director,
		makejail:     input.Makejail,
		allowedRoots: allowedRoots,
		offHost:      input.OffHost,
		resolveMount: func(rawSource string) ([]string, bool) {
			return expandCLIMountSources(rawSource, effectiveEnv, varDefaults, values, input.Paths, input.UserVars, zfsVars, effectiveBase)
		},
	})
	return formatCLICapabilities(res.findings)
}

type capGroupKey struct {
	scope string
	kind  capKind
}

var capGroupPrefixes = map[capKind]string{
	capCapAdd:         "cap_add",
	capDevice:         "devices",
	capSecurityOpt:    "security_opt",
	capJailAnnotation: "annotations",
}

func formatCLICapabilities(findings []capFinding) []string {
	type slot struct {
		literal string
		group   capGroupKey
		isGroup bool
	}
	var slots []slot
	groups := map[capGroupKey][]string{}

	for _, f := range findings {
		if f.cliExempt {
			continue
		}
		if _, grouped := capGroupPrefixes[f.kind]; grouped {
			if f.labelValue == "" {
				continue
			}
			key := capGroupKey{scope: f.scope, kind: f.kind}
			if _, exists := groups[key]; !exists {
				slots = append(slots, slot{group: key, isGroup: true})
			}
			if !slices.Contains(groups[key], f.labelValue) {
				groups[key] = append(groups[key], f.labelValue)
			}
			continue
		}
		switch f.kind {
		case capPrivileged:
			slots = append(slots, slot{literal: "privileged: true"})
		case capHostNamespace:
			slots = append(slots, slot{literal: f.labelValue})
		case capBindMount:
			slots = append(slots, slot{literal: "bind mount " + f.labelValue})
		case capDirectorOption:
			slots = append(slots, slot{literal: "director option " + f.labelValue})
		case capDirectorMakejail:
			slots = append(slots, slot{literal: "director makejail (" + f.labelValue + ")"})
		case capMakejail:
			slots = append(slots, slot{literal: "Makejail"})
		}
	}

	var out []string
	seen := map[string]bool{}
	for _, sl := range slots {
		label := sl.literal
		if sl.isGroup {
			vals := groups[sl.group]
			if len(vals) == 0 {
				continue
			}
			label = capGroupPrefixes[sl.group.kind] + " (" + strings.Join(vals, ", ") + ")"
		}
		if label != "" && !seen[label] {
			seen[label] = true
			out = append(out, label)
		}
	}
	return out
}
