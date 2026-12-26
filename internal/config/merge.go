package config

import "reflect"

func pick[T any](p, f *T) *T {
	if p != nil {
		return p
	}
	return f
}

// union keeps the fallback items first, then the new ones.
func union[T any](p, f []T) []T {
	if len(p) == 0 {
		return f
	}
	out := append(make([]T, 0, len(p)+len(f)), f...)
	for _, item := range p {
		dup := false
		for i := range out {
			if reflect.DeepEqual(out[i], item) {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, item)
		}
	}
	return out
}

func mergeMap(p, f map[string]string) map[string]string {
	if p == nil {
		return f
	}
	if f == nil {
		return p
	}
	out := make(map[string]string, len(p)+len(f))
	for k, v := range f {
		out[k] = v
	}
	for k, v := range p {
		out[k] = v
	}
	return out
}

// Merge combines two levels: p wins over f, lists are concatenated, maps are
// merged and `buffer` is replaced as a whole.
func Merge(p, f Settings) Settings {
	return Settings{
		IgnoreKeywords:              union(p.IgnoreKeywords, f.IgnoreKeywords),
		TitleTemplate:               pick(p.TitleTemplate, f.TitleTemplate),
		MessageTemplate:             pick(p.MessageTemplate, f.MessageTemplate),
		OliveTinURL:                 pick(p.OliveTinURL, f.OliveTinURL),
		OliveTinUsername:            pick(p.OliveTinUsername, f.OliveTinUsername),
		OliveTinPassword:            pick(p.OliveTinPassword, f.OliveTinPassword),
		AttachLogfile:               pick(p.AttachLogfile, f.AttachLogfile),
		AttachmentLines:             pick(p.AttachmentLines, f.AttachmentLines),
		TriggerCooldown:             pick(p.TriggerCooldown, f.TriggerCooldown),
		ContainerActionCooldown:     pick(p.ContainerActionCooldown, f.ContainerActionCooldown),
		HideFullRegex:               pick(p.HideFullRegex, f.HideFullRegex),
		RegexCaseSensitive:          pick(p.RegexCaseSensitive, f.RegexCaseSensitive),
		DisableTriggerNotifications: pick(p.DisableTriggerNotifications, f.DisableTriggerNotifications),
		MergeMatches:                pick(p.MergeMatches, f.MergeMatches),
		Buffer:                      pick(p.Buffer, f.Buffer),
		NtfyURL:                     pick(p.NtfyURL, f.NtfyURL),
		NtfyTopic:                   pick(p.NtfyTopic, f.NtfyTopic),
		NtfyToken:                   pick(p.NtfyToken, f.NtfyToken),
		NtfyUsername:                pick(p.NtfyUsername, f.NtfyUsername),
		NtfyPassword:                pick(p.NtfyPassword, f.NtfyPassword),
		NtfyPriority:                pick(p.NtfyPriority, f.NtfyPriority),
		NtfyTags:                    pick(p.NtfyTags, f.NtfyTags),
		NtfyIcon:                    pick(p.NtfyIcon, f.NtfyIcon),
		NtfyClick:                   pick(p.NtfyClick, f.NtfyClick),
		NtfyMarkdown:                pick(p.NtfyMarkdown, f.NtfyMarkdown),
		NtfyActions:                 union(p.NtfyActions, f.NtfyActions),
		NtfyHeaders:                 mergeMap(p.NtfyHeaders, f.NtfyHeaders),
		AppriseURL:                  pick(p.AppriseURL, f.AppriseURL),
		WebhookURL:                  pick(p.WebhookURL, f.WebhookURL),
		WebhookHeaders:              mergeMap(p.WebhookHeaders, f.WebhookHeaders),
	}
}

// ForDelivery resolves the notification channels of a trigger. Action buttons
// and headers set on a trigger replace the ones of `notifications:`.
func (c *Config) ForDelivery(s Settings) Settings {
	out := Merge(s, c.Notify)
	if s.NtfyActions != nil {
		out.NtfyActions = s.NtfyActions
	}
	if s.NtfyHeaders != nil {
		out.NtfyHeaders = s.NtfyHeaders
	}
	if s.WebhookHeaders != nil {
		out.WebhookHeaders = s.WebhookHeaders
	}
	return out
}

// MergeTriggers combines two matches of the same log entry (merge_matches).
func MergeTriggers(p, f Trigger) Trigger {
	out := f
	out.Settings = Merge(p.Settings, f.Settings)
	if p.Keyword != "" {
		out.Keyword = p.Keyword
	}
	if p.Regex != "" {
		out.Regex = p.Regex
	}
	out.AllOf = union(p.AllOf, f.AllOf)
	if p.ContainerAction != "" {
		out.ContainerAction = p.ContainerAction
	}
	out.OliveTinActions = union(p.OliveTinActions, f.OliveTinActions)
	if p.TriggerOn != nil {
		out.TriggerOn = p.TriggerOn
	}
	return out
}
