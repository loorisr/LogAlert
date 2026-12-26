package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Context holds everything a notification can mention. Pointers are nil when
// the information does not apply.
type Context struct {
	Event string // empty for a log match

	Target         string // container name or service.replica
	HostIdentifier string // set for multi-host and swarm setups
	Hostname       string
	Swarm          bool

	ContainerID, ContainerName, Image, Service, Stack string

	Entry    string
	Keywords []string
	Groups   map[string]any // named regex groups

	TriggerCount, TriggerTimeframe              *int
	BufferMatches, BufferSeconds, BufferedLines *int

	ExitCode, Signal *string
	Action           *Action

	Time time.Time
}

// Action is the outcome of a container action.
type Action struct {
	Requested, Type, Target, Message string
	Succeeded                        bool
}

type field struct {
	name  string
	value any
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func optional(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func (c *Context) fields() []field {
	kind, monitor := "log_match", "container"
	if c.Event != "" {
		kind = "event"
	}
	if c.Swarm {
		monitor = "swarm"
	}
	var keywords any
	list := make([]any, len(c.Keywords))
	if len(c.Keywords) > 0 {
		quoted := make([]string, len(c.Keywords))
		for i, k := range c.Keywords {
			quoted[i], list[i] = "'"+k+"'", k
		}
		keywords = strings.Join(quoted, ", ")
	}
	t := c.Time
	if t.IsZero() {
		t = time.Now()
	}
	t = t.Local()
	action := c.Action
	if action == nil {
		action = &Action{}
	}
	var succeeded any
	if c.Action != nil {
		succeeded = c.Action.Succeeded
	}
	return []field{
		{"notification_type", kind},
		{"container_id", optional(c.ContainerID[:min(12, len(c.ContainerID))])},
		{"full_container_id", optional(c.ContainerID)},
		{"container_name", optional(c.ContainerName)},
		{"service_name", optional(c.Service)},
		{"stack_name", optional(c.Stack)},
		{"target_name", c.Target},
		{"container", c.Target},
		{"docker_image", optional(c.Image)},
		{"hostname", optional(c.Hostname)},
		{"host_identifier", optional(c.HostIdentifier)},
		{"monitor_type", monitor},
		{"original_log_line", optional(c.Entry)},
		{"log_entry", optional(c.Entry)},
		{"keywords", keywords},
		{"keyword", keywords},
		{"keywords_list", list},
		{"trigger_on_count", deref(c.TriggerCount)},
		{"trigger_on_timeframe", deref(c.TriggerTimeframe)},
		{"timestamp", t.Format("2006-01-02T15:04:05Z07:00")},
		{"date", t.Format("2006-01-02")},
		{"time", t.Format("15:04:05")},
		{"datetime", t.Format("2006-01-02 15:04:05")},
		{"event", optional(c.Event)},
		{"exit_code", deref(c.ExitCode)},
		{"signal", deref(c.Signal)},
		{"buffer_match_count", deref(c.BufferMatches)},
		{"buffer_elapsed_seconds", deref(c.BufferSeconds)},
		{"buffer_line_count", deref(c.BufferedLines)},
		{"container_action_type", optional(action.Type)},
		{"container_action_string", optional(action.Requested)},
		{"container_action_target", optional(action.Target)},
		{"container_action_result_message", optional(action.Message)},
		{"container_action_succeeded", succeeded},
	}
}

// Info returns the default fields, as sent to webhooks.
func (c *Context) Info() map[string]any {
	out := map[string]any{}
	for _, f := range c.fields() {
		out[f.name] = f.value
	}
	return out
}

// JSONFields returns the content of an entry that is a JSON object.
func (c *Context) JSONFields() map[string]any {
	entry := strings.TrimSpace(c.Entry)
	if !strings.HasPrefix(entry, "{") {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(entry))
	dec.UseNumber()
	var out map[string]any
	if dec.Decode(&out) != nil || dec.More() {
		return nil
	}
	return out
}

// data is what templates see: JSON fields win over regex groups, which win
// over the default fields.
func (c *Context) data() map[string]any {
	out := c.Info()
	out["defaults"] = c.dump()
	// Name used by LoggiFly's documentation.
	out["action_result_message"] = out["container_action_result_message"]
	maps.Copy(out, c.Groups)
	fields := c.JSONFields()
	maps.Copy(out, fields)
	if fields == nil {
		fields = map[string]any{}
	}
	out["json"] = fields
	return out
}

func (c *Context) dump() string {
	var b strings.Builder
	b.WriteString("{\n")
	fields := c.fields()
	for i, f := range fields {
		var v bytes.Buffer
		enc := json.NewEncoder(&v)
		enc.SetEscapeHTML(false)
		enc.SetIndent("  ", "  ")
		_ = enc.Encode(f.value)
		fmt.Fprintf(&b, "  %q: %s", f.name, strings.TrimSpace(v.String()))
		if i < len(fields)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("}")
	return b.String()
}

// Title renders the title template, or the default title.
func (c *Context) Title(template string) string {
	if title, ok := c.custom("title", template); ok && title != "" {
		return title
	}
	title := c.defaultTitle()
	if c.HostIdentifier != "" {
		title = "[" + c.HostIdentifier + "] - " + title
	}
	if c.Action != nil {
		title += " (" + c.Action.Message + ")"
	}
	return strings.TrimSpace(title)
}

// Message renders the message template, or the default message.
func (c *Context) Message(template string) string {
	if msg, ok := c.custom("message", template); ok {
		return msg
	}
	if e, ok := events[c.Event]; ok {
		return e.message(c)
	}
	return c.Entry
}

var htmlTag = regexp.MustCompile(`(?i)</?(a|b|i|u|p|br|hr|em|h[1-6]|li|ul|ol|div|pre|code|span|font|table|tr|td|strong|body|html)(\s[^>]*)?/?>`)

// IsHTML reports whether a message template produces HTML.
func IsHTML(template string) bool { return htmlTag.MatchString(template) }

// custom reports whether the template could be used. Problems are logged and
// the default text is sent instead: a typo must not hide an alert.
func (c *Context) custom(kind, template string) (string, bool) {
	if template == "" {
		return "", false
	}
	out, err := execute(template, c.data())
	if err != nil {
		slog.Warn("template failed, using the default text", "kind", kind, "target", c.Target, "error", err)
		return "", false
	}
	return out, true
}

func (c *Context) defaultTitle() string {
	if c.Event != "" {
		if e, ok := events[c.Event]; ok {
			return e.title(c.Target) + c.buffered()
		}
		return fmt.Sprintf("Event '%s' for container %s", c.Event, c.Target)
	}
	switch k := c.Keywords; len(k) {
	case 0:
		return c.Target
	case 1:
		return fmt.Sprintf("'%s' was found%s in %s", k[0], c.buffered(), c.Target)
	case 2:
		return fmt.Sprintf("'%s' and '%s' were found in %s", k[0], k[1], c.Target)
	default:
		return fmt.Sprintf("The following keywords were found in %s: '%s'", c.Target, strings.Join(k, "', '"))
	}
}

// buffered describes how many matches a notification groups.
func (c *Context) buffered() string {
	matches, lines, out := 1, 0, ""
	if c.BufferMatches != nil {
		matches = *c.BufferMatches
	}
	if c.BufferedLines != nil {
		lines = *c.BufferedLines
	}
	if c.BufferSeconds != nil && *c.BufferSeconds > 0 {
		times := "times"
		if matches == 1 {
			times = "time"
		}
		out = fmt.Sprintf(" %d %s within %ds", matches, times, *c.BufferSeconds)
	}
	if lines > matches {
		out += fmt.Sprintf(" while collecting %d log lines", lines)
	}
	return out
}

type event struct {
	title   func(target string) string
	message func(c *Context) string
}

func wording(title, message string) event {
	return event{
		title: func(target string) string { return strings.ReplaceAll(title, "%s", target) },
		message: func(c *Context) string {
			show := func(p *string) string {
				if p == nil {
					return "unknown"
				}
				return *p
			}
			return strings.NewReplacer("%exit", show(c.ExitCode), "%signal", show(c.Signal), "%s", c.Target).Replace(message)
		},
	}
}

var events = map[string]event{
	"start":     wording("Container '%s' started", "Container '%s' was started."),
	"stop":      wording("Container '%s' stopped", "Container '%s' was stopped by a stop request."),
	"die":       wording("Container '%s' exited", "Container '%s' exited. Exit code: %exit."),
	"crash":     wording("Container '%s' crashed", "Container '%s' exited unexpectedly. Exit code: %exit."),
	"destroy":   wording("Container '%s' removed", "Container '%s' was removed."),
	"healthy":   wording("Container '%s' entered healthy state", "Health status for container '%s' changed to healthy."),
	"unhealthy": wording("Container '%s' entered unhealthy state", "Health status for container '%s' changed to unhealthy."),
	"starting":  wording("Container '%s' entered starting state", "Health status for container '%s' changed to starting."),
	"oom":       wording("OOM event for container '%s'", "Container '%s' ran out of memory (OOM)."),
	"kill":      wording("Container '%s' was killed", "Container '%s' was killed (signal: %signal)."),
	"create":    wording("Container '%s' was created", "Container '%s' was created."),
	"restart":   wording("Container '%s' was restarted", "Container '%s' was restarted."),
}

// Clean finalizes a message: literal \n sequences become line breaks and the
// length is limited (0 means unlimited).
func Clean(msg string, limit int) string {
	msg = strings.TrimSpace(strings.ReplaceAll(msg, `\n`, "\n"))
	const suffix = "\n[message shortened]"
	if limit > 0 {
		if r := []rune(msg); len(r) > limit {
			msg = strings.TrimSpace(string(r[:max(0, limit-len(suffix))])) + suffix
		}
	}
	return msg
}
