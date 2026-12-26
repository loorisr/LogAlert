package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// testdata/loggifly.json holds the effective configurations computed by
// LoggiFly 2.2.0 itself for a set of inputs.
type goldenCase struct {
	Name          string
	YAML          string
	Env           map[string]string
	Error         bool
	Settings      map[string]any
	Notifications map[string]map[string]any
	Results       []struct {
		Host      string
		Target    map[string]any
		Container struct {
			Name           string
			Labels         map[string]string
			Service, Stack string
			ServiceLabels  map[string]string `json:"service_labels"`
		}
	}
}

// normalize hides representation details: numbers and booleans become
// strings, empty values disappear.
func normalize(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range t {
			if n := normalize(e); n != nil && !(k == "clear" && n == "false") {
				out[k] = n
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		if len(t) == 0 {
			return nil
		}
		out := make([]any, len(t))
		for i := range t {
			out[i] = normalize(t[i])
		}
		return out
	case nil:
		return nil
	}
	return fmt.Sprint(v)
}

func toAny(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return normalize(out)
}

func flatten(t *Target) any {
	if t == nil {
		return nil
	}
	return struct {
		Keywords []Trigger `json:"keywords"`
		Events   []Trigger `json:"container_events"`
		Settings
	}{t.Keywords, t.Events, t.Settings}
}

func TestSameAsLoggiFly(t *testing.T) {
	data, err := os.ReadFile("testdata/loggifly.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			for k, v := range c.Env {
				t.Setenv(k, v)
			}
			cfg, err := Parse([]byte(c.YAML))
			if (err != nil) != c.Error {
				t.Fatalf("error = %v, want error: %v", err, c.Error)
			}
			if err != nil {
				return
			}
			for _, r := range c.Results {
				ct := Container{
					Name: r.Container.Name, Labels: r.Container.Labels,
					Service: r.Container.Service, Stack: r.Container.Stack, ServiceLabels: r.Container.ServiceLabels,
				}
				got := cfg.Resolve(ct, r.Host)
				g, w := toAny(t, flatten(got.Target)), normalize(map[string]any(r.Target))
				if !reflect.DeepEqual(g, w) {
					gj, _ := json.MarshalIndent(g, "", " ")
					wj, _ := json.MarshalIndent(w, "", " ")
					t.Errorf("%s on %s (%s)\n--- got\n%s\n--- want\n%s", ct.Name, r.Host, got.Reason, gj, wj)
				}
			}
			want := map[string]any{}
			for service, fields := range c.Notifications {
				for k, v := range fields {
					want[service+"_"+k] = v
				}
			}
			if g, w := toAny(t, cfg.Notify), normalize(want); !reflect.DeepEqual(g, w) {
				t.Errorf("notifications: got %v, want %v", g, w)
			}
			s, a := c.Settings, cfg.App
			got := []any{a.LogLevel, a.MultiLineEntries, a.CompactSummary, a.ReloadConfig, float64(a.MaxMessageLength)}
			if a.LogLevel == "" {
				got[0] = "INFO"
			}
			exp := []any{s["log_level"], s["multi_line_entries"], s["compact_summary_message"], s["reload_config"], s["max_message_length"]}
			if !reflect.DeepEqual(got, exp) {
				t.Errorf("settings: got %v, want %v", got, exp)
			}
			sys, ok := s["system_notifications"].(map[string]any)
			if !ok {
				all := s["system_notifications"]
				sys = map[string]any{"start": all, "shutdown": all, "config_reload": all, "monitor_event": all}
			}
			if w := (SystemNotifications{sys["start"].(bool), sys["shutdown"].(bool), sys["config_reload"].(bool), sys["monitor_event"].(bool)}); a.System != w {
				t.Errorf("system notifications: got %+v, want %+v", a.System, w)
			}
		})
	}
}

func parse(t *testing.T, yaml string) *Config {
	t.Helper()
	c, err := Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The following cases fail or misbehave in LoggiFly.
func TestFixedLoggiFlyBugs(t *testing.T) {
	t.Run("SWARM_SERVICES without swarm rules", func(t *testing.T) {
		t.Setenv("SWARM_SERVICES", "web")
		if parse(t, "").Resolve(Container{Service: "web"}, "h").Target == nil {
			t.Error("service should be monitored")
		}
	})
	t.Run("SWARM_SERVICES and SWARM_STACKS", func(t *testing.T) {
		t.Setenv("SWARM_SERVICES", "web")
		t.Setenv("SWARM_STACKS", "prod")
		c := parse(t, "swarm: {rules: [{service_name: q, keywords: [a]}]}")
		for _, ct := range []Container{{Service: "web"}, {Service: "x", Stack: "prod"}, {Service: "q"}} {
			if c.Resolve(ct, "h").Target == nil {
				t.Errorf("%+v should be monitored", ct)
			}
		}
	})
	t.Run("stack rule ignores services without stack", func(t *testing.T) {
		c := parse(t, "swarm: {rules: [{stack_name: prod, keywords: [a]}]}")
		if c.Resolve(Container{Service: "solo"}, "h").Target != nil {
			t.Error("service without stack must not match a stack rule")
		}
		if c.Resolve(Container{Service: "a", Stack: "prod"}, "h").Target == nil {
			t.Error("service of the stack should match")
		}
	})
	t.Run("empty sections", func(t *testing.T) {
		parse(t, "settings:\nglobal:\ncontainers:\n  rules:\nnotifications:\n")
	})
	t.Run("single switch refined by environment", func(t *testing.T) {
		t.Setenv("SYSTEM_NOTIFICATIONS_START", "true")
		if s := parse(t, "settings: {system_notifications: false}").App.System; !s.Start || s.Shutdown {
			t.Errorf("got %+v", s)
		}
	})
}

func TestLenientMode(t *testing.T) {
	t.Setenv("STRICT_CONFIG", "false")
	c := parse(t, "foo: 1\ncontainers: {rules: [{container_name: a, bar: 1, keywords: [ok, {regex: '('}]}, {keywords: [x]}]}")
	if len(c.Containers.Rules) != 1 || len(c.Containers.Rules[0].Keywords) != 1 {
		t.Errorf("got %+v", c.Containers.Rules)
	}
}

func TestV1Hint(t *testing.T) {
	_, err := Parse([]byte("containers: {web: {keywords: [a]}}\nglobal_keywords: {keywords: [b]}"))
	if err == nil || !strings.Contains(err.Error(), "migrate-to-v2") {
		t.Errorf("got %v", err)
	}
}

func TestSecretFileAndMasking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "url")
	if err := os.WriteFile(path, []byte("pover://user@token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APPRISE_URL_FILE", path)
	t.Setenv("OLIVETIN_PASSWORD", "hunter2")
	c := parse(t, "containers: {rules: [{container_name: a, apprise_url: 'pover://x@y', webhook_headers: {Authorization: zzz}}]}")
	if Val(c.Notify.AppriseURL) != "pover://user@token" {
		t.Errorf("got %q", Val(c.Notify.AppriseURL))
	}
	for _, secret := range []string{"token", "hunter2", "x@y", "zzz"} {
		if strings.Contains(c.YAML(), secret) {
			t.Errorf("secret %q leaked:\n%s", secret, c.YAML())
		}
	}
}

func TestYAMLAnchors(t *testing.T) {
	c := parse(t, `
containers:
  rules:
    - &base {container_name: a, ntfy_topic: t, keywords: &kw [x, 007]}
    - {<<: *base, container_name: b, ntfy_topic: u}
`)
	r := c.Containers.Rules[1]
	if Val(r.NtfyTopic) != "u" || len(r.Keywords) != 2 || r.Keywords[1].Keyword != "007" {
		t.Errorf("got %+v", r)
	}
}

func TestGlobs(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"web-*", "web-1", true}, {"web-*", "Web-1", false}, {"*", "", true}, {"a?c", "abc", true},
		{"a?c", "ac", false}, {"[ab]x", "bx", true}, {"[!ab]x", "bx", false}, {"[!ab]x", "cx", true},
		{"[a-c]*", "cat", true}, {"a.c", "abc", false}, {"a[", "a[", true}, {"x/*", "x/y/z", true}, {"é*", "été", true},
		{"[]a]", "]", true},
	} {
		if got := (Globs{NewGlob(c.pattern)}).Match(c.name); got != c.want {
			t.Errorf("%q ~ %q = %v", c.pattern, c.name, got)
		}
	}
}
