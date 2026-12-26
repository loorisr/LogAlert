package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// parseYAML turns a document into maps, lists, strings and nil. Scalars keep
// their literal text, so `keyword: 007` or `topic: 1234` stay intact.
func parseYAML(data []byte) (map[string]any, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return map[string]any{}, nil
	}
	v, err := fromNode(doc.Content[0], 0)
	if err != nil {
		return nil, err
	}
	switch m := v.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return m, nil
	}
	return nil, errors.New("the top level must be a mapping")
}

func fromNode(n *yaml.Node, depth int) (any, error) {
	if depth > 100 {
		return nil, fmt.Errorf("line %d: nesting too deep", n.Line)
	}
	switch n.Kind {
	case yaml.AliasNode:
		return fromNode(n.Alias, depth+1)
	case yaml.ScalarNode:
		if n.ShortTag() == "!!null" {
			return nil, nil
		}
		return n.Value, nil
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			v, err := fromNode(c, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case yaml.MappingNode:
		out := map[string]any{}
		var merges []map[string]any
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			val, err := fromNode(v, depth+1)
			if err != nil {
				return nil, err
			}
			if k.ShortTag() == "!!merge" {
				switch m := val.(type) {
				case map[string]any:
					merges = append(merges, m)
				case []any:
					for _, e := range m {
						if mm, ok := e.(map[string]any); ok {
							merges = append(merges, mm)
						}
					}
				}
				continue
			}
			if k.Kind != yaml.ScalarNode {
				return nil, fmt.Errorf("line %d: unsupported mapping key", k.Line)
			}
			if _, dup := out[k.Value]; dup {
				slog.Warn("duplicate key in config, the last one wins", "key", k.Value, "line", k.Line)
			}
			out[k.Value] = val
		}
		for _, m := range merges {
			for k, v := range m {
				if _, ok := out[k]; !ok {
					out[k] = v
				}
			}
		}
		return out, nil
	}
	return nil, nil
}

// section returns the mapping stored under key, creating it when absent.
func section(m map[string]any, key string) map[string]any {
	if s, ok := m[key].(map[string]any); ok {
		return s
	}
	s := map[string]any{}
	m[key] = s
	return s
}

var secretKeys = map[string]bool{
	"token": true, "password": true, "ntfy_token": true, "ntfy_password": true,
	"olivetin_password": true, "apprise_url": true, "apprise": true,
	"headers": true, "ntfy_headers": true, "webhook_headers": true,
}

// String shows the effective configuration of a container, without secrets.
func (t *Target) String() string {
	data, _ := json.Marshal(struct {
		Keywords []Trigger `json:"keywords,omitempty"`
		Events   []Trigger `json:"container_events,omitempty"`
		Settings
	}{t.Keywords, t.Events, t.Settings})
	var tree any
	_ = json.Unmarshal(data, &tree)
	return toYAML(tree)
}

func mask(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			if secretKeys[k] && e != nil {
				out[k] = "**********"
			} else {
				out[k] = mask(e)
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = mask(e)
		}
		return out
	}
	return v
}

// YAML renders the configuration (file + environment) with secrets hidden.
func (c *Config) YAML() string { return toYAML(c.tree) }

func toYAML(tree any) string {
	var b strings.Builder
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	_ = enc.Encode(mask(tree))
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
