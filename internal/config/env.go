package config

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// Env looks a variable up like LoggiFly does: LOGGIFLY_<KEY> wins over <KEY>,
// and an empty LOGGIFLY_<KEY> hides an unrelated <KEY>. In addition,
// <KEY>_FILE names a file holding the value (Docker secrets).
func Env(key string) (string, bool) {
	for _, name := range []string{"LOGGIFLY_" + key, key} {
		if v, ok := os.LookupEnv(name); ok {
			return v, strings.TrimSpace(v) != ""
		}
		if path := os.Getenv(name + "_FILE"); path != "" {
			data, err := os.ReadFile(path)
			if err != nil {
				slog.Error("cannot read secret file", "variable", name+"_FILE", "error", err)
				return "", false
			}
			return strings.TrimSpace(string(data)), true
		}
	}
	return "", false
}

// EnvOr returns the variable or a default value.
func EnvOr(key, def string) string {
	if v, ok := Env(key); ok {
		return v
	}
	return def
}

// EnvBool reports whether the variable is "true".
func EnvBool(key string) bool {
	v, _ := Env(key)
	return strings.EqualFold(strings.TrimSpace(v), "true")
}

// EnvInt returns the variable as an integer, or def when invalid or < lowest.
func EnvInt(key string, def, lowest int) int {
	v, _ := Env(key)
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= lowest {
		return n
	}
	return def
}

func envList(key string) []any {
	v, ok := Env(key)
	if !ok {
		return nil
	}
	return splitList(v)
}

func splitList(v string) []any {
	var out []any
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// applyEnv overrides the file configuration with environment variables.
func applyEnv(tree map[string]any) {
	set := func(m map[string]any, field, key string) {
		if v, ok := Env(key); ok {
			m[field] = v
		}
	}

	settings := section(tree, "settings")
	for _, f := range []string{"log_level", "multi_line_entries", "compact_summary_message", "reload_config", "max_message_length"} {
		set(settings, f, strings.ToUpper(f))
	}
	if v, ok := Env("SYSTEM_NOTIFICATIONS"); ok {
		settings["system_notifications"] = v
	} else {
		for _, f := range []string{"start", "shutdown", "config_reload", "monitor_event"} {
			v, ok := Env("SYSTEM_NOTIFICATIONS_" + strings.ToUpper(f))
			if !ok {
				continue
			}
			if all, isStr := settings["system_notifications"].(string); isStr {
				settings["system_notifications"] = map[string]any{
					"start": all, "shutdown": all, "config_reload": all, "monitor_event": all,
				}
			}
			section(settings, "system_notifications")[f] = v
		}
	}

	global := section(tree, "global")
	defaults := section(global, "defaults")
	for _, f := range []string{
		"title_template", "message_template", "olivetin_url", "olivetin_username", "olivetin_password",
		"attach_logfile", "trigger_cooldown", "container_action_cooldown", "attachment_lines", "hide_full_regex",
		"regex_case_sensitive", "disable_trigger_notifications", "merge_matches",
	} {
		set(defaults, f, strings.ToUpper(f))
	}
	if l := envList("IGNORE_KEYWORDS"); l != nil {
		defaults["ignore_keywords"] = l
	}
	for _, f := range []string{"seconds", "mode", "max_lines"} {
		if v, ok := Env("BUFFER_" + strings.ToUpper(f)); ok {
			section(defaults, "buffer")[f] = v
		}
	}
	if l := envList("GLOBAL_KEYWORDS"); l != nil {
		have, _ := global["keywords"].([]any)
		global["keywords"] = append(have, l...)
	}

	for service, fields := range map[string][]string{
		"ntfy":    {"url", "topic", "token", "username", "password", "priority", "tags", "icon", "click", "markdown"},
		"apprise": {"url"},
		"webhook": {"url"},
	} {
		for _, f := range fields {
			if v, ok := Env(strings.ToUpper(service + "_" + f)); ok {
				section(section(tree, "notifications"), service)[f] = v
			}
		}
	}

	list := func(key string, path ...string) {
		l := envList(key)
		if l == nil {
			return
		}
		m := tree
		for _, p := range path[:len(path)-1] {
			m = section(m, p)
		}
		m[path[len(path)-1]] = l
	}
	rule := func(key, source, id, names string) {
		l := envList(key)
		if l == nil {
			return
		}
		s := section(tree, source)
		have, _ := s["rules"].([]any)
		s["rules"] = append([]any{map[string]any{
			"id": id, "match": map[string]any{"include": map[string]any{names: l}},
		}}, have...)
	}
	list("CONTAINERS_KEYWORDS", "containers", "keywords")
	list("CONTAINERS_CONTAINER_EVENTS", "containers", "container_events")
	list("CONTAINERS_SCOPE_HOSTS", "containers", "scope", "hosts")
	list("CONTAINERS_NEVER_MONITOR", "containers", "never_monitor", "container_names")
	rule("CONTAINERS", "containers", "environment-rule", "container_names")
	list("SWARM_KEYWORDS", "swarm", "keywords")
	list("SWARM_CONTAINER_EVENTS", "swarm", "container_events")
	list("SWARM_SCOPE_HOSTS", "swarm", "scope", "hosts")
	list("SWARM_SERVICES_NEVER_MONITOR", "swarm", "never_monitor", "service_names")
	list("SWARM_STACKS_NEVER_MONITOR", "swarm", "never_monitor", "stack_names")
	rule("SWARM_STACKS", "swarm", "environment-rule-2", "stack_names")
	rule("SWARM_SERVICES", "swarm", "environment-rule-1", "service_names")
}
