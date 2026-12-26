package config

import "strings"

// Container is the metadata used to decide whether and how to monitor.
type Container struct {
	Name, ID, Image string
	Labels          map[string]string

	// Swarm only.
	Service, Stack string
	ServiceLabels  map[string]string
}

func (c Container) IsSwarm() bool { return c.Service != "" }

// Decision tells whether a container is monitored; Target is nil when not.
type Decision struct {
	Target *Target
	Reason string
}

func (n Names) matchAny(c Container) bool {
	return n.Containers.Match(c.Name) && !c.IsSwarm() ||
		c.IsSwarm() && n.Services.Match(c.Service) ||
		c.Stack != "" && n.Stacks.Match(c.Stack)
}

// matchAll requires every configured kind of name to match.
func (n Names) matchAll(c Container) bool {
	return !n.empty() &&
		(n.Containers == nil || n.Containers.Match(c.Name)) &&
		(n.Services == nil || n.Services.Match(c.Service)) &&
		(n.Stacks == nil || c.Stack != "" && n.Stacks.Match(c.Stack))
}

func inScope(hosts Globs, host string) bool { return len(hosts) == 0 || hosts.Match(host) }

func (r Rule) matches(c Container, host string) bool {
	return r.Enabled && inScope(r.Hosts, host) && !r.Exclude.matchAny(c) && r.Include.matchAll(c)
}

func labelTrue(labels map[string]string, key string) bool {
	return strings.EqualFold(strings.TrimSpace(labels[labelPrefix+key]), "true")
}

func labelFalse(labels map[string]string, key string) bool {
	return strings.EqualFold(strings.TrimSpace(labels[labelPrefix+key]), "false")
}

// Resolve applies labels, never_monitor, scopes and rules, in that order, and
// merges the levels: global < source < group < rule < labels.
func (c *Config) Resolve(ct Container, host string) Decision {
	src, swarm := c.Containers, ct.IsSwarm()
	sources := []map[string]string{ct.Labels}
	if swarm {
		src = c.Swarm
		sources = []map[string]string{ct.ServiceLabels, ct.Labels}
	}
	if src == nil {
		src = &Source{}
	}

	var label *Rule
	for _, labels := range sources {
		if labelFalse(labels, "monitor") {
			return Decision{Reason: "disabled by label"}
		}
		if labelTrue(labels, "monitor") {
			label = decodeLabels(ct.Name, labels, swarm)
			if labelTrue(labels, "ignore_config") {
				if label == nil {
					return Decision{Reason: "invalid labels and loggifly.ignore_config is set"}
				}
				return Decision{Reason: "labels only", Target: &Target{
					label.Keywords, label.Events, Merge(label.Settings, builtinDefaults()),
				}}
			}
			break
		}
	}
	if src.Never.matchAny(ct) {
		return Decision{Reason: "never_monitor"}
	}
	if !inScope(src.Hosts, host) {
		return Decision{Reason: "host out of scope"}
	}

	settings := Merge(src.Defaults, c.Defaults)
	keywords := append([]Trigger(nil), src.Keywords...)
	events := append([]Trigger(nil), src.Events...)
	var rules []Rule
	for _, r := range src.Rules {
		if r.matches(ct, host) {
			rules = append(rules, r)
		}
	}
	for _, g := range src.Groups {
		if !inScope(g.Hosts, host) || g.Never.matchAny(ct) {
			continue
		}
		matched := false
		for _, r := range g.Rules {
			if r.matches(ct, host) {
				rules = append(rules, r)
				matched = true
			}
		}
		if matched {
			settings = Merge(g.Defaults, settings)
			keywords = append(keywords, g.Keywords...)
			events = append(events, g.Events...)
		}
	}
	if len(rules) == 0 && label == nil {
		return Decision{Reason: "no matching rule"}
	}

	var merged Rule
	var why []string
	if label != nil {
		why = append(why, "labels")
	}
	for _, r := range rules {
		merged.Keywords = union(r.Keywords, merged.Keywords)
		merged.Events = union(r.Events, merged.Events)
		merged.Settings = Merge(r.Settings, merged.Settings)
		why = append(why, r.ID)
	}
	t := &Target{
		Keywords: append(append(keywords, merged.Keywords...), c.Keywords...),
		Events:   append(events, merged.Events...),
		Settings: Merge(merged.Settings, settings),
	}
	if label != nil {
		t.Keywords = union(label.Keywords, t.Keywords)
		t.Events = union(label.Events, t.Events)
		t.Settings = Merge(label.Settings, t.Settings)
	}
	return Decision{Target: t, Reason: strings.Join(why, ", ")}
}
