package compose

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// SetServicePlatforms writes `platform: <value>` onto each named service that
// does not already declare one, preserving comments and key order.
func SetServicePlatforms(composeYAML string, platforms map[string]string) (string, error) {
	if len(platforms) == 0 {
		return composeYAML, nil
	}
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
	changed := false
	for i := 0; i+1 < len(services.Content); i += 2 {
		name := services.Content[i].Value
		plat := strings.TrimSpace(platforms[name])
		if plat == "" {
			continue
		}
		svc := deref(services.Content[i+1])
		if svc == nil || svc.Kind != yaml.MappingNode {
			continue
		}
		if cur := mapGet(svc, "platform"); cur != nil && strings.TrimSpace(cur.Value) != "" {
			continue
		}
		svc = prepareServiceForWrite(root, services, i+1)
		mapSet(svc, "platform", scalar(plat))
		changed = true
	}
	if !changed {
		return composeYAML, nil
	}
	return encodeRoot(root)
}
