package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// setDirectorGPU injects or removes per-jail dynamic devfs rules and GPU env
// vars inside appjail-director.yml. Global /etc/devfs.rules is never touched,
// and only render nodes (dri, dri/renderD*, drm, drm/<N>) are exposed.
func setDirectorGPU(directorYML string, targetServices []string, enabled bool, devices []string, gids []int, extraEnv map[string]string) (string, error) {
	if strings.TrimSpace(directorYML) == "" {
		return directorYML, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(directorYML), &doc); err != nil {
		return "", fmt.Errorf("parse appjail-director.yml: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return directorYML, nil
	}
	root := doc.Content[0]
	names := directorServiceNames(root)
	if len(names) == 0 {
		return directorYML, nil
	}

	targets := make(map[string]bool, len(targetServices))
	for _, s := range targetServices {
		if s = strings.TrimSpace(s); s != "" {
			targets[s] = true
		}
	}
	if len(targets) == 0 {
		targets[names[0]] = true
	}

	gid := 44
	if len(gids) > 0 {
		gid = gids[0]
	}

	gpuRules := appjailGPUDevfsRules(devices, gid)
	changed := false
	for _, name := range names {
		if !targets[name] {
			continue
		}
		svc := directorService(root, name)
		if svc == nil {
			continue
		}
		if enabled {
			if len(gpuRules) > 0 {
				var cur *yaml.Node
				for i := 0; i+1 < len(svc.Content); i += 2 {
					if svc.Content[i].Value == "options" && svc.Content[i+1].Kind == yaml.SequenceNode {
						cur = svc.Content[i+1]
						break
					}
				}
				if cur == nil {
					cur = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
					setServiceOptions(svc, cur)
				}
				seen := map[string]bool{}
				for _, n := range cur.Content {
					if n.Kind == yaml.MappingNode && len(n.Content) >= 2 && n.Content[0].Value == "device" {
						seen[strings.TrimSpace(n.Content[1].Value)] = true
					}
				}
				for _, rule := range gpuRules {
					if seen[rule] {
						continue
					}
					cur.Content = append(cur.Content, &yaml.Node{
						Kind: yaml.MappingNode, Tag: "!!map",
						Content: []*yaml.Node{
							{Kind: yaml.ScalarNode, Tag: "!!str", Value: "device"},
							{Kind: yaml.ScalarNode, Tag: "!!str", Value: rule},
						},
					})
					changed = true
				}
			}
			if setDirectorEnvKey(svc, "VIDEO_GID", strconv.Itoa(gid)) {
				changed = true
			}
			keys := make([]string, 0, len(extraEnv))
			for k := range extraEnv {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if setDirectorEnvKey(svc, k, extraEnv[k]) {
					changed = true
				}
			}
		} else {
			if removeDirectorGPUOptions(svc) {
				changed = true
			}
			if removeDirectorEnvKey(svc, "VIDEO_GID") {
				changed = true
			}
			for k := range extraEnv {
				if removeDirectorEnvKey(svc, k) {
					changed = true
				}
			}
		}
	}
	if !changed {
		return directorYML, nil
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return "", fmt.Errorf("encode appjail-director.yml: %w", err)
	}
	return string(out), nil
}

func appjailGPUDevfsRules(devices []string, gid int) []string {
	var rules []string
	var drmNums []string
	hasDRI := false
	seenDRM := map[string]bool{}
	for _, d := range devices {
		d = strings.TrimSpace(d)
		if strings.HasPrefix(d, "/dev/dri/renderD") {
			hasDRI = true
		} else if strings.HasPrefix(d, "/dev/drm/") {
			num := strings.TrimPrefix(d, "/dev/drm/")
			if num != "" && !strings.Contains(num, "/") && !seenDRM[num] {
				seenDRM[num] = true
				drmNums = append(drmNums, num)
			}
		}
	}
	if hasDRI {
		rules = append(rules,
			"path dri unhide mode 0755",
			"path dri/renderD* unhide",
		)
	}
	if len(drmNums) > 0 {
		rules = append(rules, "path drm unhide mode 0755")
		for _, num := range drmNums {
			rules = append(rules, fmt.Sprintf("path drm/%s unhide mode 0660 group %d", num, gid))
		}
	}
	return rules
}

func isAppJailGPUDevfsRule(rule string) bool {
	r := strings.TrimSpace(rule)
	return strings.HasPrefix(r, "path dri ") ||
		strings.HasPrefix(r, "path dri/renderD") ||
		strings.HasPrefix(r, "path drm ") ||
		strings.HasPrefix(r, "path drm/")
}

func removeDirectorGPUOptions(svc *yaml.Node) bool {
	for i := 0; i+1 < len(svc.Content); i += 2 {
		if svc.Content[i].Value != "options" || svc.Content[i+1].Kind != yaml.SequenceNode {
			continue
		}
		seq := svc.Content[i+1]
		var kept []*yaml.Node
		removed := false
		for _, n := range seq.Content {
			if n.Kind == yaml.MappingNode && len(n.Content) >= 2 && n.Content[0].Value == "device" && isAppJailGPUDevfsRule(n.Content[1].Value) {
				removed = true
				continue
			}
			kept = append(kept, n)
		}
		if !removed {
			return false
		}
		if len(kept) == 0 {
			svc.Content = append(svc.Content[:i], svc.Content[i+2:]...)
		} else {
			seq.Content = kept
		}
		return true
	}
	return false
}

// isDirectorOCIService reports whether a director service runs an OCI image
// (either already carrying an `oci:` block, or a `container:` / `from:` option).
func isDirectorOCIService(svc *yaml.Node) bool {
	for i := 0; i+1 < len(svc.Content); i += 2 {
		if svc.Content[i].Value == "oci" && svc.Content[i+1].Kind == yaml.MappingNode {
			return true
		}
		if svc.Content[i].Value == "options" && svc.Content[i+1].Kind == yaml.SequenceNode {
			for _, n := range svc.Content[i+1].Content {
				if n.Kind == yaml.MappingNode && len(n.Content) >= 2 && (n.Content[0].Value == "container" || n.Content[0].Value == "from") {
					return true
				}
			}
		}
	}
	return false
}

// directorEnvOwner returns the mapping node that holds container environment
// entries: `oci` for OCI services (creating `oci:` on demand when writing),
// or the service itself for classic Makejail services.
func directorEnvOwner(svc *yaml.Node, createOCI bool) *yaml.Node {
	for i := 0; i+1 < len(svc.Content); i += 2 {
		if svc.Content[i].Value == "oci" && svc.Content[i+1].Kind == yaml.MappingNode {
			return svc.Content[i+1]
		}
	}
	if createOCI && isDirectorOCIService(svc) {
		ociNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		svc.Content = append(svc.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "oci"},
			ociNode,
		)
		return ociNode
	}
	return svc
}

func setDirectorEnvKey(svc *yaml.Node, key, val string) bool {
	owner := directorEnvOwner(svc, true)
	var envSeq *yaml.Node
	for i := 0; i+1 < len(owner.Content); i += 2 {
		if owner.Content[i].Value == "environment" && owner.Content[i+1].Kind == yaml.SequenceNode {
			envSeq = owner.Content[i+1]
			break
		}
	}
	if envSeq == nil {
		envSeq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		owner.Content = append(owner.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "environment"},
			envSeq,
		)
	}
	for _, n := range envSeq.Content {
		if n.Kind == yaml.MappingNode && len(n.Content) >= 2 && n.Content[0].Value == key {
			if n.Content[1].Value == val {
				return false
			}
			n.Content[1].Value = val
			return true
		}
	}
	envSeq.Content = append(envSeq.Content, &yaml.Node{
		Kind: yaml.MappingNode, Tag: "!!map",
		Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: val},
		},
	})
	return true
}

func removeEnvFromOwner(owner *yaml.Node, key string) bool {
	for i := 0; i+1 < len(owner.Content); i += 2 {
		if owner.Content[i].Value != "environment" || owner.Content[i+1].Kind != yaml.SequenceNode {
			continue
		}
		envSeq := owner.Content[i+1]
		var kept []*yaml.Node
		removed := false
		for _, n := range envSeq.Content {
			if n.Kind == yaml.MappingNode && len(n.Content) >= 2 && n.Content[0].Value == key {
				removed = true
				continue
			}
			kept = append(kept, n)
		}
		if !removed {
			return false
		}
		if len(kept) == 0 {
			owner.Content = append(owner.Content[:i], owner.Content[i+2:]...)
		} else {
			envSeq.Content = kept
		}
		return true
	}
	return false
}

func removeDirectorEnvKey(svc *yaml.Node, key string) bool {
	changed := false
	// Clean both oci.environment and top-level environment (for upgrades from older writes).
	for i := 0; i+1 < len(svc.Content); i += 2 {
		if svc.Content[i].Value == "oci" && svc.Content[i+1].Kind == yaml.MappingNode {
			if removeEnvFromOwner(svc.Content[i+1], key) {
				changed = true
				if len(svc.Content[i+1].Content) == 0 {
					svc.Content = append(svc.Content[:i], svc.Content[i+2:]...)
				}
			}
			break
		}
	}
	if removeEnvFromOwner(svc, key) {
		changed = true
	}
	return changed
}

func updateStackDirectorGPUFile(dir string, targetServices []string, enabled bool, devices []string, gids []int, extraEnv map[string]string) error {
	p := filepath.Join(dir, "appjail-director.yml")
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	updated, err := setDirectorGPU(string(b), targetServices, enabled, devices, gids, extraEnv)
	if err != nil || updated == string(b) {
		return err
	}
	return os.WriteFile(p, []byte(updated), 0o644)
}
