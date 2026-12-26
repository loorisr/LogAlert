package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

const v1Hint = "this looks like a LoggiFly v1 configuration; convert it first, " +
	"see https://clemcer.github.io/LoggiFly/guide/migrate-to-v2"

// Path is the location of the configuration file.
func Path() string { return EnvOr("CONFIG_PATH", "/config/config.yaml") }

// Strict reports whether configuration problems are fatal (the default).
func Strict() bool {
	v, ok := Env("STRICT_CONFIG")
	return !ok || strings.EqualFold(strings.TrimSpace(v), "true")
}

// Load reads the file, applies the environment and validates the result. A
// missing file is fine: everything can come from the environment.
func Load(path string) (c *Config, found bool, err error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	found = err == nil
	c, err = Parse(data)
	return c, found, err
}

// Parse builds a configuration from YAML content and the environment.
func Parse(data []byte) (*Config, error) {
	tree, err := parseYAML(data)
	if err != nil {
		return nil, fmt.Errorf("invalid YAML: %w", err)
	}
	v1 := isV1(tree)
	applyEnv(tree)
	d := &decoder{strict: Strict()}
	c := d.config(tree)
	if len(d.errs) > 0 {
		msg := "invalid configuration:\n  - " + strings.Join(d.errs, "\n  - ")
		if v1 {
			msg += "\n" + v1Hint
		} else {
			msg += "\n(set STRICT_CONFIG=false to turn these errors into warnings)"
		}
		return nil, errors.New(msg)
	}
	return c, nil
}

func isV1(tree map[string]any) bool {
	if tree["version"] == "2" {
		return false
	}
	if tree["global_keywords"] != nil || tree["swarm_services"] != nil || tree["hosts"] != nil {
		return true
	}
	c, _ := tree["containers"].(map[string]any)
	for _, k := range []string{"rules", "groups", "never_monitor", "scope", "keywords", "container_events", "defaults"} {
		if _, ok := c[k]; ok {
			return false
		}
	}
	return len(c) > 0
}

// Level is a set of settings together with its place in the configuration.
type Level struct {
	Path string
	Settings
}

// Levels lists every place where settings are defined.
func (c *Config) Levels() []Level {
	out := []Level{{"notifications", c.Notify}, {"global.defaults", c.Defaults}}
	triggers := func(path string, lists ...[]Trigger) {
		for _, l := range lists {
			for _, t := range l {
				name := t.Keyword + t.Regex + t.Event
				if name == "" {
					name = "all_of"
				}
				out = append(out, Level{path + " (" + name + ")", t.Settings})
			}
		}
	}
	rules := func(path string, list []Rule) {
		for _, r := range list {
			p := path + "." + r.ID
			out = append(out, Level{p, r.Settings})
			triggers(p, r.Keywords, r.Events)
		}
	}
	triggers("global.keywords", c.Keywords)
	for path, s := range map[string]*Source{"containers": c.Containers, "swarm": c.Swarm} {
		if s == nil {
			continue
		}
		out = append(out, Level{path + ".defaults", s.Defaults})
		triggers(path, s.Keywords, s.Events)
		rules(path, s.Rules)
		for i, g := range s.Groups {
			p := fmt.Sprintf("%s.groups.%d", path, i)
			out = append(out, Level{p + ".defaults", g.Defaults})
			triggers(p, g.Keywords, g.Events)
			rules(p, g.Rules)
		}
	}
	return out
}
