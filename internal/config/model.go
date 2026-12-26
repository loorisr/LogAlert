// Package config loads LoggiFly v2 compatible configuration: YAML file,
// environment variables and container labels.
package config

import "encoding/json"

// Settings are the inheritable options. nil means "not set at this level".
type Settings struct {
	IgnoreKeywords []Matcher `json:"ignore_keywords,omitempty"`

	TitleTemplate   *string `json:"title_template,omitempty"`
	MessageTemplate *string `json:"message_template,omitempty"`

	OliveTinURL      *string `json:"olivetin_url,omitempty"`
	OliveTinUsername *string `json:"olivetin_username,omitempty"`
	OliveTinPassword *string `json:"olivetin_password,omitempty"`

	AttachLogfile               *bool   `json:"attach_logfile,omitempty"`
	AttachmentLines             *int    `json:"attachment_lines,omitempty"`
	TriggerCooldown             *int    `json:"trigger_cooldown,omitempty"`
	ContainerActionCooldown     *int    `json:"container_action_cooldown,omitempty"`
	HideFullRegex               *bool   `json:"hide_full_regex,omitempty"`
	RegexCaseSensitive          *bool   `json:"regex_case_sensitive,omitempty"`
	DisableTriggerNotifications *bool   `json:"disable_trigger_notifications,omitempty"`
	MergeMatches                *bool   `json:"merge_matches,omitempty"`
	Buffer                      *Buffer `json:"buffer,omitempty"`

	NtfyURL      *string           `json:"ntfy_url,omitempty"`
	NtfyTopic    *string           `json:"ntfy_topic,omitempty"`
	NtfyToken    *string           `json:"ntfy_token,omitempty"`
	NtfyUsername *string           `json:"ntfy_username,omitempty"`
	NtfyPassword *string           `json:"ntfy_password,omitempty"`
	NtfyPriority *string           `json:"ntfy_priority,omitempty"`
	NtfyTags     *string           `json:"ntfy_tags,omitempty"`
	NtfyIcon     *string           `json:"ntfy_icon,omitempty"`
	NtfyClick    *string           `json:"ntfy_click,omitempty"`
	NtfyMarkdown *bool             `json:"ntfy_markdown,omitempty"`
	NtfyActions  []NtfyAction      `json:"ntfy_actions,omitempty"`
	NtfyHeaders  map[string]string `json:"ntfy_headers,omitempty"`

	AppriseURL *string `json:"apprise_url,omitempty"`

	WebhookURL     *string           `json:"webhook_url,omitempty"`
	WebhookHeaders map[string]string `json:"webhook_headers,omitempty"`
}

// Matcher is a plain keyword or a regex; exactly one field is set.
type Matcher struct {
	Keyword string `json:"keyword,omitempty"`
	Regex   string `json:"regex,omitempty"`
}

type Buffer struct {
	Seconds  int    `json:"seconds"`
	Mode     string `json:"mode"` // "matching" or "all"
	MaxLines int    `json:"max_lines,omitempty"`
}

type TriggerOn struct {
	Count     int `json:"count"`
	Timeframe int `json:"timeframe"`
}

type NtfyAction struct {
	Action  string            `json:"action"`
	Label   string            `json:"label"`
	URL     string            `json:"url,omitempty"`
	Clear   bool              `json:"clear,omitempty"`
	Method  string            `json:"method,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    *string           `json:"body,omitempty"`
	Intent  string            `json:"intent,omitempty"`
	Extras  map[string]string `json:"extras,omitempty"`
}

type OliveTinArgument struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type OliveTinAction struct {
	ID        string             `json:"id"`
	Arguments []OliveTinArgument `json:"arguments,omitempty"`
}

// Trigger is an entry of `keywords` (keyword, regex or all_of) or of
// `container_events` (event).
type Trigger struct {
	Keyword string    `json:"keyword,omitempty"`
	Regex   string    `json:"regex,omitempty"`
	AllOf   []Matcher `json:"all_of,omitempty"`
	Event   string    `json:"event,omitempty"`

	ContainerAction string           `json:"container_action,omitempty"`
	OliveTinActions []OliveTinAction `json:"olivetin_actions,omitempty"`
	TriggerOn       *TriggerOn       `json:"trigger_on,omitempty"`

	Settings
}

// Key identifies a trigger with its whole configuration.
func (t Trigger) Key() string {
	b, _ := json.Marshal(t)
	return string(b)
}

// Names is an include/exclude/never_monitor criteria block.
type Names struct {
	Containers Globs
	Services   Globs
	Stacks     Globs
}

type Rule struct {
	ID       string
	Enabled  bool
	Hosts    Globs
	Include  Names
	Exclude  Names
	Keywords []Trigger
	Events   []Trigger
	Settings
}

type Group struct {
	Hosts    Globs
	Never    Names
	Defaults Settings
	Keywords []Trigger
	Events   []Trigger
	Rules    []Rule
}

// Source is the `containers:` or `swarm:` block.
type Source struct {
	Hosts    Globs
	Never    Names
	Defaults Settings
	Keywords []Trigger
	Events   []Trigger
	Rules    []Rule
	Groups   []Group
}

type SystemNotifications struct {
	Start, Shutdown, ConfigReload, MonitorEvent bool
}

type App struct {
	LogLevel         string
	MultiLineEntries bool
	CompactSummary   bool
	ReloadConfig     bool
	MaxMessageLength int
	System           SystemNotifications
}

type Config struct {
	App        App
	Notify     Settings // the `notifications:` block, stored under the same names
	Defaults   Settings // global.defaults on top of the built-in defaults
	Keywords   []Trigger
	Containers *Source
	Swarm      *Source

	tree map[string]any // normalized input, kept for display
}

// Target is the effective configuration of one container.
type Target struct {
	Keywords []Trigger
	Events   []Trigger
	Settings
}

func ptr[T any](v T) *T { return &v }

func builtinDefaults() Settings {
	return Settings{
		AttachLogfile:               ptr(false),
		AttachmentLines:             ptr(20),
		TriggerCooldown:             ptr(0),
		ContainerActionCooldown:     ptr(60),
		HideFullRegex:               ptr(false),
		RegexCaseSensitive:          ptr(true),
		DisableTriggerNotifications: ptr(false),
		MergeMatches:                ptr(false),
	}
}

// Val dereferences an optional setting, returning the zero value when unset.
func Val[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}
