package compose

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// FreeBSDGPUCDIDevice is the OCI CDI device reference fjordd writes to
// /var/run/cdi/fjord-gpu.json on FreeBSD so Podman/ocijail exposes
// /dev/dri/renderD* and mode 0660 group <video> /dev/drm/<N> per container.
const FreeBSDGPUCDIDevice = "fjord.daemonless.io/gpu=all"

// SetServiceGPU adds or removes DRM render-node GPU passthrough (`devices`,
// `group_add`, `VIDEO_GID`, and manifest `extraEnv`) on the target services,
// preserving comments and unrelated entries. When targetServices is empty,
// applies to the sole service (or first service in document order).
// Only render nodes (/dev/dri/renderD* and /dev/drm/*) are managed; display
// card* nodes and global /etc/devfs.rules are never touched.
func SetServiceGPU(composeYAML string, targetServices []string, enabled bool, devices []string, gids []int, extraEnv map[string]string) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return "", fmt.Errorf("parse compose: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("compose is not a YAML mapping")
	}
	root := doc.Content[0]
	services := mapGet(root, "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return "", fmt.Errorf("compose has no services")
	}

	targets := make(map[string]bool, len(targetServices))
	for _, s := range targetServices {
		if s = strings.TrimSpace(s); s != "" {
			targets[s] = true
		}
	}
	if len(targets) == 0 && len(services.Content) >= 2 {
		// Default to the sole/first service (document order).
		targets[services.Content[0].Value] = true
	}

	gidStrs := make([]string, 0, len(gids))
	gidSet := make(map[string]bool, len(gids))
	for _, g := range gids {
		s := strconv.Itoa(g)
		if !gidSet[s] {
			gidSet[s] = true
			gidStrs = append(gidStrs, s)
		}
	}

	envKeys := make(map[string]bool, len(extraEnv)+1)
	if len(gidStrs) > 0 || !enabled {
		envKeys["VIDEO_GID"] = true
	}
	extraKeys := make([]string, 0, len(extraEnv))
	for k := range extraEnv {
		if strings.TrimSpace(k) != "" {
			envKeys[k] = true
			extraKeys = append(extraKeys, k)
		}
	}
	sort.Strings(extraKeys)

	changed := false
	for i := 0; i+1 < len(services.Content); i += 2 {
		name := services.Content[i].Value
		if !targets[name] {
			continue
		}
		svc := deref(services.Content[i+1])
		if svc == nil || svc.Kind != yaml.MappingNode {
			continue
		}
		svc = prepareServiceForWrite(root, services, i+1)

		if enabled {
			mappedDevs := formatGPUDeviceMappings(devices)
			if len(mappedDevs) == 1 && mappedDevs[0] == FreeBSDGPUCDIDevice {
				// Replace any legacy raw /dev/drm/* or /dev/dri/renderD* entries with the CDI ref.
				if updateSeqRemove(svc, "devices", func(s string) bool {
					return strings.TrimSpace(s) != FreeBSDGPUCDIDevice && isGPUDeviceMapping(s)
				}) {
					changed = true
				}
			}
			if updateSeqAdd(svc, "devices", mappedDevs) {
				changed = true
			}
			if updateSeqAdd(svc, "group_add", gidStrs) {
				changed = true
			}
			if len(gidStrs) > 0 {
				if setServiceEnvKey(svc, "VIDEO_GID", gidStrs[0]) {
					changed = true
				}
			}
			for _, k := range extraKeys {
				if setServiceEnvKey(svc, k, extraEnv[k]) {
					changed = true
				}
			}
		} else {
			if updateSeqRemove(svc, "devices", isGPUDeviceMapping) {
				changed = true
			}
			dropGIDs := make(map[string]bool, len(gidSet)+1)
			for g := range gidSet {
				dropGIDs[g] = true
			}
			if existingGID := getServiceEnvKey(svc, "VIDEO_GID"); existingGID != "" {
				dropGIDs[existingGID] = true
			}
			if len(dropGIDs) > 0 {
				if updateSeqRemove(svc, "group_add", func(s string) bool { return dropGIDs[strings.TrimSpace(s)] }) {
					changed = true
				}
			} else {
				// Always strip FreeBSD's default video GID 44 when disabling without probe data.
				if updateSeqRemove(svc, "group_add", func(s string) bool { return strings.TrimSpace(s) == "44" }) {
					changed = true
				}
			}
			for k := range envKeys {
				if removeServiceEnvKey(svc, k) {
					changed = true
				}
			}
		}
	}
	if !changed {
		return composeYAML, nil
	}
	return encodeRoot(root)
}

// HasServiceGPU reports whether any service in composeYAML maps a /dev/dri or
// /dev/drm device node.
func HasServiceGPU(composeYAML string) bool {
	if strings.TrimSpace(composeYAML) == "" {
		return false
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return false
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return false
	}
	services := mapGet(doc.Content[0], "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(services.Content); i += 2 {
		svc := deref(services.Content[i+1])
		if svc == nil || svc.Kind != yaml.MappingNode {
			continue
		}
		devs := mapGet(svc, "devices")
		if devs == nil || devs.Kind != yaml.SequenceNode {
			continue
		}
		for _, n := range devs.Content {
			switch n.Kind {
			case yaml.ScalarNode:
				if hasGPUDeviceMapping(n.Value) {
					return true
				}
			case yaml.MappingNode:
				if src := mapGet(n, "source"); src != nil && hasGPUDeviceMapping(src.Value) {
					return true
				}
			}
		}
	}
	return false
}

func hasGPUDeviceMapping(spec string) bool {
	spec = strings.TrimSpace(spec)
	if spec == FreeBSDGPUCDIDevice {
		return true
	}
	host, _, _ := strings.Cut(spec, ":")
	host = strings.TrimSpace(host)
	return host == "/dev/dri" || strings.HasPrefix(host, "/dev/dri/") ||
		host == "/dev/drm" || strings.HasPrefix(host, "/dev/drm/")
}

func getServiceEnvKey(svc *yaml.Node, key string) string {
	env := mapGet(svc, "environment")
	if env == nil {
		return ""
	}
	switch env.Kind {
	case yaml.MappingNode:
		if cur := mapGet(env, key); cur != nil {
			return strings.TrimSpace(cur.Value)
		}
	case yaml.SequenceNode:
		prefix := key + "="
		for _, n := range env.Content {
			if strings.HasPrefix(n.Value, prefix) {
				return strings.TrimSpace(strings.TrimPrefix(n.Value, prefix))
			}
		}
	}
	return ""
}

func formatGPUDeviceMappings(devices []string) []string {
	hasDRM := false
	for _, d := range devices {
		if strings.HasPrefix(strings.TrimSpace(d), "/dev/drm/") {
			hasDRM = true
			break
		}
	}
	if hasDRM {
		// On FreeBSD, /dev/dri/renderD* is a symlink to ../drm/<N> and
		// Podman refuses symlinks while unhiding /dev/drm/* as 0600. Use
		// fjordd's CDI spec so ocijail applies per-container devfs rules
		// exposing renderD* and mode 0660 /dev/drm/<N> cleanly.
		return []string{FreeBSDGPUCDIDevice}
	}
	var out []string
	seen := make(map[string]bool, len(devices))
	for _, d := range devices {
		d = strings.TrimSpace(d)
		if !isGPURenderNodePath(d) {
			continue
		}
		spec := d + ":" + d
		if !seen[spec] {
			seen[spec] = true
			out = append(out, spec)
		}
	}
	return out
}

func isGPURenderNodePath(p string) bool {
	return p == FreeBSDGPUCDIDevice || strings.HasPrefix(p, "/dev/dri/renderD") || strings.HasPrefix(p, "/dev/drm/")
}

func isGPUDeviceMapping(spec string) bool {
	spec = strings.TrimSpace(spec)
	if spec == FreeBSDGPUCDIDevice {
		return true
	}
	host, _, _ := strings.Cut(spec, ":")
	return isGPURenderNodePath(host)
}

func updateSeqAdd(svc *yaml.Node, key string, items []string) bool {
	if len(items) == 0 {
		return false
	}
	seq := mapGet(svc, key)
	if seq == nil {
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		mapSet(svc, key, seq)
	}
	if seq.Kind != yaml.SequenceNode {
		return false
	}
	existing := make(map[string]bool, len(seq.Content))
	for _, n := range seq.Content {
		existing[strings.TrimSpace(n.Value)] = true
	}
	changed := false
	for _, item := range items {
		if existing[item] {
			continue
		}
		seq.Content = append(seq.Content, scalar(item))
		existing[item] = true
		changed = true
	}
	return changed
}

func updateSeqRemove(svc *yaml.Node, key string, drop func(string) bool) bool {
	seq := mapGet(svc, key)
	if seq == nil || seq.Kind != yaml.SequenceNode {
		return false
	}
	var kept []*yaml.Node
	removed := false
	for _, n := range seq.Content {
		if drop(n.Value) {
			removed = true
			continue
		}
		kept = append(kept, n)
	}
	if !removed {
		return false
	}
	if len(kept) == 0 {
		mapDelete(svc, key)
	} else {
		seq.Content = kept
	}
	return true
}

func setServiceEnvKey(svc *yaml.Node, key, val string) bool {
	env := mapGet(svc, "environment")
	if env == nil {
		env = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		mapSet(svc, "environment", env)
	}
	switch env.Kind {
	case yaml.MappingNode:
		if cur := mapGet(env, key); cur != nil && cur.Value == val {
			return false
		}
		mapSet(env, key, scalar(val))
		return true
	case yaml.SequenceNode:
		prefix := key + "="
		want := prefix + val
		for _, n := range env.Content {
			if strings.HasPrefix(n.Value, prefix) {
				if n.Value == want {
					return false
				}
				n.Value = want
				return true
			}
		}
		env.Content = append(env.Content, scalar(want))
		return true
	}
	return false
}

func removeServiceEnvKey(svc *yaml.Node, key string) bool {
	env := mapGet(svc, "environment")
	if env == nil {
		return false
	}
	switch env.Kind {
	case yaml.MappingNode:
		if mapGet(env, key) == nil {
			return false
		}
		mapDelete(env, key)
		if len(env.Content) == 0 {
			mapDelete(svc, "environment")
		}
		return true
	case yaml.SequenceNode:
		prefix := key + "="
		var kept []*yaml.Node
		removed := false
		for _, n := range env.Content {
			if strings.HasPrefix(n.Value, prefix) || n.Value == key {
				removed = true
				continue
			}
			kept = append(kept, n)
		}
		if !removed {
			return false
		}
		if len(kept) == 0 {
			mapDelete(svc, "environment")
		} else {
			env.Content = kept
		}
		return true
	}
	return false
}
