package config

import (
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/loorisr/logalert/internal/rx"
)

// Events are the supported `container_events`.
var Events = []string{"start", "stop", "die", "crash", "destroy", "healthy",
	"unhealthy", "starting", "oom", "kill", "create", "restart"}

// Actions are the supported container actions.
var Actions = []string{"stop", "restart", "start"}

// decoder collects every problem. In strict mode they are errors, otherwise
// the offending item is ignored with a warning.
type decoder struct {
	strict bool
	errs   []string
}

func (d *decoder) fail(path, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if path = strings.TrimPrefix(path, "."); path != "" {
		msg = path + ": " + msg
	}
	if d.strict {
		d.errs = append(d.errs, msg)
	} else {
		slog.Warn("ignoring error in config: " + msg)
	}
}

// object reads the fields of a mapping and reports the unknown ones.
type object struct {
	d    *decoder
	path string
	m    map[string]any
	seen map[string]bool
}

func (d *decoder) object(path string, v any) *object {
	o := &object{d: d, path: path, seen: map[string]bool{}}
	switch m := v.(type) {
	case nil:
	case map[string]any:
		o.m = m
	default:
		d.fail(path, "must be a mapping")
	}
	return o
}

func (o *object) at(key string) string { return o.path + "." + key }

func (o *object) get(key string) any {
	o.seen[key] = true
	return o.m[key]
}

func (o *object) done() {
	for _, k := range sortedKeys(o.m) {
		if !o.seen[k] {
			o.d.fail(o.path, "unknown field %q", k)
		}
	}
}

func (o *object) str(key string) *string {
	switch v := o.get(key).(type) {
	case nil:
		return nil
	case string:
		return &v
	}
	o.d.fail(o.at(key), "must be a string")
	return nil
}

func (o *object) text(key string) string { return Val(o.str(key)) }

func (o *object) boolean(key string) *bool {
	s := o.str(key)
	if s == nil {
		return nil
	}
	b, ok := parseBool(*s)
	if !ok {
		o.d.fail(o.at(key), "must be true or false, not %q", *s)
		return nil
	}
	return &b
}

func parseBool(s string) (value, ok bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "t", "yes", "y", "on", "1":
		return true, true
	case "false", "f", "no", "n", "off", "0":
		return false, true
	}
	return false, false
}

func (o *object) integer(key string, lowest int) *int {
	s := o.str(key)
	if s == nil {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(*s))
	if err != nil {
		o.d.fail(o.at(key), "must be an integer, not %q", *s)
		return nil
	}
	if n < lowest {
		o.d.fail(o.at(key), "must be at least %d", lowest)
		return nil
	}
	return &n
}

func (o *object) strMap(key string) map[string]string {
	v := o.get(key)
	if v == nil {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		o.d.fail(o.at(key), "must be a mapping")
		return nil
	}
	out := make(map[string]string, len(m))
	for _, k := range sortedKeys(m) {
		switch e := m[k].(type) {
		case nil:
		case string:
			out[k] = e
		default:
			o.d.fail(o.at(key)+"."+k, "must be a string")
		}
	}
	return out
}

func (o *object) list(key string) []any {
	switch v := o.get(key).(type) {
	case nil:
		return nil
	case []any:
		return v
	}
	o.d.fail(o.at(key), "must be a list")
	return nil
}

func (o *object) globs(key string) Globs {
	v := o.get(key)
	if s, ok := v.(string); ok {
		v = []any{s}
	}
	if v == nil {
		return nil
	}
	items, ok := v.([]any)
	if !ok {
		o.d.fail(o.at(key), "must be a list of names")
		return nil
	}
	var out Globs
	for i, e := range items {
		if s, ok := e.(string); ok {
			out = append(out, NewGlob(s))
		} else {
			o.d.fail(fmt.Sprintf("%s.%d", o.at(key), i), "must be a string")
		}
	}
	return out
}

// ---- settings -------------------------------------------------------------

func (o *object) settings() Settings {
	s := Settings{
		IgnoreKeywords:              o.matchers("ignore_keywords"),
		TitleTemplate:               o.str("title_template"),
		MessageTemplate:             o.str("message_template"),
		OliveTinURL:                 o.str("olivetin_url"),
		OliveTinUsername:            o.str("olivetin_username"),
		OliveTinPassword:            o.str("olivetin_password"),
		AttachLogfile:               o.boolean("attach_logfile"),
		AttachmentLines:             o.integer("attachment_lines", 0),
		TriggerCooldown:             o.integer("trigger_cooldown", 0),
		ContainerActionCooldown:     o.integer("container_action_cooldown", 10),
		HideFullRegex:               o.boolean("hide_full_regex"),
		RegexCaseSensitive:          o.boolean("regex_case_sensitive"),
		DisableTriggerNotifications: o.boolean("disable_trigger_notifications"),
		MergeMatches:                o.boolean("merge_matches"),
		Buffer:                      o.buffer("buffer"),
	}
	ntfy := o.ntfy("ntfy_")
	ntfy.AppriseURL = o.appriseURL("apprise_url")
	ntfy.WebhookURL = o.str("webhook_url")
	ntfy.WebhookHeaders = o.strMap("webhook_headers")
	return Merge(s, ntfy)
}

func (o *object) ntfy(prefix string) Settings {
	return Settings{
		NtfyURL:      o.str(prefix + "url"),
		NtfyTopic:    o.str(prefix + "topic"),
		NtfyToken:    o.str(prefix + "token"),
		NtfyUsername: o.str(prefix + "username"),
		NtfyPassword: o.str(prefix + "password"),
		NtfyPriority: o.priority(prefix + "priority"),
		NtfyTags:     o.str(prefix + "tags"),
		NtfyIcon:     o.str(prefix + "icon"),
		NtfyClick:    o.str(prefix + "click"),
		NtfyMarkdown: o.boolean(prefix + "markdown"),
		NtfyActions:  o.ntfyActions(prefix + "actions"),
		NtfyHeaders:  o.strMap(prefix + "headers"),
	}
}

// appriseURL accepts one string (possibly holding several URLs) or a list.
func (o *object) appriseURL(key string) *string {
	items, ok := o.get(key).([]any)
	if !ok {
		return o.str(key)
	}
	var urls []string
	for _, e := range items {
		if s, ok := e.(string); ok {
			urls = append(urls, s)
		}
	}
	return ptr(strings.Join(urls, ", "))
}

func (o *object) priority(key string) *string {
	s := o.str(key)
	if s == nil {
		return nil
	}
	p := strings.TrimSpace(*s)
	if !slices.Contains([]string{"1", "2", "3", "4", "5", "min", "low", "default", "high", "max", "urgent"}, p) {
		o.d.fail(o.at(key), "must be 1-5, min, low, default, high, max or urgent, not %q", p)
		return ptr("3")
	}
	return &p
}

func (o *object) buffer(key string) *Buffer {
	v := o.get(key)
	if v == nil {
		return nil
	}
	b := o.d.object(o.at(key), v)
	seconds, maxLines, mode := b.integer("seconds", 0), b.integer("max_lines", 1), b.text("mode")
	b.done()
	if b.m == nil {
		return nil
	}
	if seconds == nil {
		o.d.fail(b.path, "'seconds' is required")
		return nil
	}
	if mode == "" {
		mode = "matching"
	}
	if mode != "matching" && mode != "all" {
		o.d.fail(b.at("mode"), "must be 'matching' or 'all', not %q", mode)
		return nil
	}
	return &Buffer{Seconds: *seconds, Mode: mode, MaxLines: Val(maxLines)}
}

func (o *object) ntfyActions(key string) []NtfyAction {
	allowed := map[string][]string{
		"view":      {"url"},
		"http":      {"url", "method", "headers", "body"},
		"broadcast": {"intent", "extras"},
	}
	var out []NtfyAction
	for i, item := range o.list(key) {
		a := o.d.object(fmt.Sprintf("%s.%d", o.at(key), i), item)
		if a.m == nil {
			continue
		}
		act := NtfyAction{Action: a.text("action"), Label: a.text("label"), Clear: Val(a.boolean("clear"))}
		fields, ok := allowed[act.Action]
		if !ok {
			o.d.fail(a.at("action"), "must be one of view, http or broadcast, not %q", act.Action)
			continue
		}
		for _, f := range fields {
			switch f {
			case "url":
				act.URL = a.text(f)
			case "method":
				act.Method = a.text(f)
			case "headers":
				act.Headers = a.strMap(f)
			case "body":
				act.Body = a.str(f)
			case "intent":
				act.Intent = a.text(f)
			case "extras":
				act.Extras = a.strMap(f)
			}
		}
		a.done()
		switch {
		case act.Label == "":
			o.d.fail(a.path, "'label' is required")
		case act.URL == "" && act.Action != "broadcast":
			o.d.fail(a.path, "'url' is required for action %q", act.Action)
		case len(out) == 3:
			o.d.fail(a.path, "ntfy supports at most 3 actions")
		default:
			out = append(out, act)
		}
	}
	return out
}

// ---- keywords and events ----------------------------------------------------

func (d *decoder) matcher(path string, v any) (Matcher, bool) {
	if s, ok := v.(string); ok {
		if s == "" {
			d.fail(path, "keyword must not be empty")
			return Matcher{}, false
		}
		return Matcher{Keyword: s}, true
	}
	o := d.object(path, v)
	m := Matcher{Keyword: o.text("keyword"), Regex: o.text("regex")}
	o.done()
	if (m.Keyword == "") == (m.Regex == "") {
		d.fail(path, "set exactly one of 'keyword' or 'regex'")
		return m, false
	}
	return m, d.regex(o.at("regex"), m.Regex)
}

func (d *decoder) regex(path, pattern string) bool {
	if _, err := rx.Compile(pattern, false); err != nil {
		d.fail(path, "invalid regex %q: %v", pattern, err)
		return false
	}
	return true
}

func (o *object) matchers(key string) []Matcher {
	var out []Matcher
	for i, item := range o.list(key) {
		if m, ok := o.d.matcher(fmt.Sprintf("%s.%d", o.at(key), i), item); ok {
			out = append(out, m)
		}
	}
	return out
}

func (o *object) keywords(key string, swarm bool) []Trigger {
	var out []Trigger
	for i, item := range o.list(key) {
		path := fmt.Sprintf("%s.%d", o.at(key), i)
		if s, ok := item.(string); ok {
			item = map[string]any{"keyword": s}
		}
		k := o.d.object(path, item)
		if k.m == nil {
			continue
		}
		kinds := 0
		for _, f := range []string{"keyword", "regex", "all_of"} {
			if k.get(f) != nil {
				kinds++
			}
		}
		t := Trigger{Keyword: k.text("keyword"), Regex: k.text("regex"), AllOf: k.matchers("all_of")}
		k.trigger(&t, swarm)
		k.done()
		switch {
		case kinds != 1:
			o.d.fail(path, "set exactly one of 'keyword', 'regex' or 'all_of'")
		case t.Keyword == "" && t.Regex == "" && len(t.AllOf) == 0:
			o.d.fail(path, "keyword must not be empty")
		case o.d.regex(k.at("regex"), t.Regex):
			out = append(out, t)
		}
	}
	return out
}

func (o *object) events(key string, swarm bool) []Trigger {
	var out []Trigger
	for i, item := range o.list(key) {
		path := fmt.Sprintf("%s.%d", o.at(key), i)
		if s, ok := item.(string); ok {
			item = map[string]any{"event": s}
		}
		e := o.d.object(path, item)
		if e.m == nil {
			continue
		}
		t := Trigger{Event: strings.TrimSpace(e.text("event"))}
		e.trigger(&t, swarm)
		e.done()
		if !slices.Contains(Events, t.Event) {
			o.d.fail(e.at("event"), "%q is not a valid event, use one of %s", t.Event, strings.Join(Events, ", "))
			continue
		}
		out = append(out, t)
	}
	return out
}

func (o *object) trigger(t *Trigger, swarm bool) {
	t.Settings = o.settings()
	t.ContainerAction = o.containerAction("container_action", swarm)
	t.OliveTinActions = o.oliveTinActions()
	if v := o.get("trigger_on"); v != nil {
		on := o.d.object(o.at("trigger_on"), v)
		count, timeframe := on.integer("count", 2), on.integer("timeframe", 1)
		on.done()
		switch {
		case count != nil && timeframe != nil:
			t.TriggerOn = &TriggerOn{*count, *timeframe}
		case on.m["count"] == nil || on.m["timeframe"] == nil:
			o.d.fail(on.path, "'count' and 'timeframe' are required")
		}
	}
}

func (o *object) containerAction(key string, swarm bool) string {
	s := strings.TrimSpace(o.text(key))
	if s == "" {
		return ""
	}
	action, target, hasTarget := strings.Cut(s, "@")
	switch {
	case !slices.Contains(Actions, strings.TrimSpace(action)):
		o.d.fail(o.at(key), "must be one of %s, optionally followed by @container", strings.Join(Actions, ", "))
	case hasTarget && (strings.TrimSpace(target) == "" || strings.Contains(target, "@")):
		o.d.fail(o.at(key), "must look like 'action' or 'action@container'")
	case swarm && !hasTarget:
		o.d.fail(o.at(key), "swarm services need a target: 'action@container'")
	default:
		return s
	}
	return ""
}

func (o *object) oliveTinActions() []OliveTinAction {
	var out []OliveTinAction
	for i, item := range o.list("olivetin_actions") {
		a := o.d.object(fmt.Sprintf("%s.%d", o.at("olivetin_actions"), i), item)
		act := OliveTinAction{ID: a.text("id")}
		for j, arg := range a.list("arguments") {
			ao := o.d.object(fmt.Sprintf("%s.%d", a.at("arguments"), j), arg)
			name, value := ao.str("name"), ao.str("value")
			ao.done()
			if name == nil || value == nil {
				o.d.fail(ao.path, "'name' and 'value' are required")
				continue
			}
			act.Arguments = append(act.Arguments, OliveTinArgument{*name, *value})
		}
		a.done()
		if act.ID == "" {
			o.d.fail(a.path, "'id' is required")
			continue
		}
		out = append(out, act)
	}
	if id := o.text("olivetin_action_id"); id != "" {
		out = append(out, OliveTinAction{ID: id})
	}
	return out
}

// ---- sources ------------------------------------------------------------------

func (o *object) hosts() Globs {
	v := o.get("scope")
	if v == nil {
		return nil
	}
	s := o.d.object(o.at("scope"), v)
	defer s.done()
	return s.globs("hosts")
}

func (d *decoder) names(path string, v any, swarm bool) Names {
	var n Names
	if v == nil {
		return n
	}
	o := d.object(path, v)
	if swarm {
		n.Services, n.Stacks = o.globs("service_names"), o.globs("stack_names")
	} else {
		n.Containers = o.globs("container_names")
	}
	o.done()
	if o.m != nil && n.empty() {
		d.fail(path, "at least one name is required")
	}
	return n
}

func (n Names) empty() bool {
	return len(n.Containers)+len(n.Services)+len(n.Stacks) == 0
}

func (d *decoder) rule(path string, v any, swarm bool) (Rule, bool) {
	o := d.object(path, v)
	if o.m == nil {
		return Rule{}, false
	}
	r := Rule{
		ID: o.text("id"), Enabled: true, Hosts: o.hosts(),
		Keywords: o.keywords("keywords", swarm), Events: o.events("container_events", swarm),
		Settings: o.settings(),
	}
	if e := o.boolean("enabled"); e != nil {
		r.Enabled = *e
	}
	short := Names{}
	if swarm {
		short.Services, short.Stacks = o.globs("service_name"), o.globs("stack_name")
	} else {
		short.Containers = o.globs("container_name")
	}
	match := o.get("match")
	o.done()
	switch {
	case match == nil && short.empty():
		if swarm {
			d.fail(path, "set 'service_name', 'stack_name' or a 'match' block")
		} else {
			d.fail(path, "set 'container_name' or a 'match' block")
		}
		return r, false
	case match != nil && !short.empty():
		d.fail(path, "use either the name shorthand or the 'match' block, not both")
		return r, false
	case match == nil:
		r.Include = short
	default:
		m := d.object(o.at("match"), match)
		include := m.get("include")
		if include == nil {
			d.fail(m.path, "'include' is required")
		}
		r.Include = d.names(m.at("include"), include, swarm)
		r.Exclude = d.names(m.at("exclude"), m.get("exclude"), swarm)
		m.done()
		if r.Include.empty() {
			return r, false
		}
	}
	return r, true
}

func (o *object) rules(swarm bool) []Rule {
	var out []Rule
	for i, item := range o.list("rules") {
		if r, ok := o.d.rule(fmt.Sprintf("%s.%d", o.at("rules"), i), item, swarm); ok {
			out = append(out, r)
		}
	}
	return out
}

func (d *decoder) source(path string, v any, swarm bool) *Source {
	if v == nil {
		return nil
	}
	o := d.object(path, v)
	s := &Source{
		Hosts: o.hosts(), Never: d.names(o.at("never_monitor"), o.get("never_monitor"), swarm),
		Keywords: o.keywords("keywords", swarm), Events: o.events("container_events", swarm),
		Rules: o.rules(swarm),
	}
	def := d.object(o.at("defaults"), o.get("defaults"))
	s.Defaults = def.settings()
	def.done()
	for i, item := range o.list("groups") {
		g := d.object(fmt.Sprintf("%s.%d", o.at("groups"), i), item)
		group := Group{
			Hosts: g.hosts(), Never: d.names(g.at("never_monitor"), g.get("never_monitor"), swarm),
			Keywords: g.keywords("keywords", swarm), Events: g.events("container_events", swarm),
			Rules: g.rules(swarm),
		}
		gd := d.object(g.at("defaults"), g.get("defaults"))
		group.Defaults = gd.settings()
		gd.done()
		if len(g.list("rules")) == 0 {
			d.fail(g.path, "a group must have at least one rule")
		}
		g.done()
		s.Groups = append(s.Groups, group)
	}
	o.done()
	d.assignIDs(path, s)
	return s
}

func (d *decoder) assignIDs(path string, s *Source) {
	seen := map[string]bool{}
	assign := func(rules []Rule, prefix string) {
		for i := range rules {
			if id := rules[i].ID; id != "" {
				if seen[id] {
					d.fail(path, "duplicate rule id %q", id)
					rules[i].ID = ""
				}
				seen[id] = true
			}
		}
		n := 1
		for i := range rules {
			if rules[i].ID != "" {
				continue
			}
			for seen[fmt.Sprintf("%s-%d", prefix, n)] {
				n++
			}
			rules[i].ID = fmt.Sprintf("%s-%d", prefix, n)
			seen[rules[i].ID] = true
		}
	}
	assign(s.Rules, "rule")
	for i := range s.Groups {
		assign(s.Groups[i].Rules, fmt.Sprintf("group-%d-rule", i+1))
	}
}

// ---- root ----------------------------------------------------------------------

func (d *decoder) config(tree map[string]any) *Config {
	o := d.object("", tree)
	c := &Config{tree: tree}
	if v := o.str("version"); v != nil && strings.TrimSpace(*v) != "2" {
		d.fail("version", "must be 2")
	}

	g := d.object("global", o.get("global"))
	c.Keywords = g.keywords("keywords", false)
	def := d.object("global.defaults", g.get("defaults"))
	c.Defaults = Merge(def.settings(), builtinDefaults())
	def.done()
	g.done()

	c.App = d.app(o.get("settings"))
	c.Notify = d.notifications(o.get("notifications"))
	c.Containers = d.source("containers", o.get("containers"), false)
	c.Swarm = d.source("swarm", o.get("swarm"), true)
	o.done()
	return c
}

func (d *decoder) app(v any) App {
	o := d.object("settings", v)
	or := func(p *bool, def bool) bool {
		if p == nil {
			return def
		}
		return *p
	}
	a := App{
		LogLevel:         strings.ToUpper(strings.TrimSpace(o.text("log_level"))),
		MultiLineEntries: or(o.boolean("multi_line_entries"), true),
		CompactSummary:   or(o.boolean("compact_summary_message"), false),
		ReloadConfig:     or(o.boolean("reload_config"), true),
		MaxMessageLength: 20000,
		System:           SystemNotifications{true, true, true, true},
	}
	if n := o.integer("max_message_length", 0); n != nil {
		a.MaxMessageLength = *n
	}
	if _, isMap := o.m["system_notifications"].(map[string]any); isMap {
		s := d.object("settings.system_notifications", o.get("system_notifications"))
		a.System = SystemNotifications{
			Start: or(s.boolean("start"), true), Shutdown: or(s.boolean("shutdown"), true),
			ConfigReload: or(s.boolean("config_reload"), true), MonitorEvent: or(s.boolean("monitor_event"), true),
		}
		s.done()
	} else if b := o.boolean("system_notifications"); b != nil {
		a.System = SystemNotifications{*b, *b, *b, *b}
	}
	o.done()
	return a
}

func (d *decoder) notifications(v any) Settings {
	o := d.object("notifications", v)
	var s Settings
	if raw := o.get("ntfy"); raw != nil {
		n := d.object("notifications.ntfy", raw)
		s = Merge(n.ntfy(""), Settings{NtfyPriority: ptr("3"), NtfyTags: ptr("kite,mag")})
		n.done()
		for _, key := range []string{"url", "topic"} {
			if n.text(key) == "" {
				d.fail(n.at(key), "is required")
			}
		}
	}
	if raw := o.get("apprise"); raw != nil {
		a := d.object("notifications.apprise", raw)
		s.AppriseURL = a.appriseURL("url")
		a.done()
		if Val(s.AppriseURL) == "" {
			d.fail(a.at("url"), "is required")
		}
	}
	if raw := o.get("webhook"); raw != nil {
		w := d.object("notifications.webhook", raw)
		s.WebhookURL, s.WebhookHeaders = w.str("url"), w.strMap("headers")
		w.done()
		if Val(s.WebhookURL) == "" {
			d.fail(w.at("url"), "is required")
		}
	}
	o.done()
	return s
}
