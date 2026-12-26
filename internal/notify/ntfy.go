package notify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/loorisr/logalert/internal/config"
)

// ntfy only shows a short text next to an attachment, and it must travel in
// a header.
const ntfyCaptionLimit = 1000

func (s *Sender) ntfy(set config.Settings, msg Message) channel {
	h := http.Header{}
	put := func(name string, value string) {
		if value != "" {
			// RFC 2047 encodes accents, emojis and line breaks.
			h.Set(name, mime.BEncoding.Encode("utf-8", value))
		}
	}
	put("Title", strings.TrimSpace(strings.ReplaceAll(msg.Title, "\n", " ")))
	put("Priority", config.Val(set.NtfyPriority))
	put("Tags", config.Val(set.NtfyTags))
	put("Icon", config.Val(set.NtfyIcon))
	put("Click", config.Val(set.NtfyClick))
	put("Actions", ntfyActions(set.NtfyActions))
	if config.Val(set.NtfyMarkdown) {
		put("Markdown", "true")
	}
	if token := config.Val(set.NtfyToken); token != "" {
		h.Set("Authorization", "Bearer "+token)
	} else if user, pass := config.Val(set.NtfyUsername), config.Val(set.NtfyPassword); user != "" && pass != "" {
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+pass)))
	}
	for k, v := range set.NtfyHeaders {
		h.Del(k)
		put(k, v)
	}
	body, timeout := msg.Body, 15*time.Second
	if a := msg.Attachment; a != nil {
		for _, alias := range []string{"X-Message", "Message", "M"} {
			h.Del(alias)
		}
		caption := []rune(msg.Body)
		if len(caption) > ntfyCaptionLimit {
			caption = append(caption[:ntfyCaptionLimit-1], '…')
		}
		put("Filename", a.Name)
		put("X-Message", string(caption))
		body, timeout = a.Content, 60*time.Second
	}
	target := strings.TrimRight(config.Val(set.NtfyURL), "/") + "/" + strings.Trim(config.Val(set.NtfyTopic), "/")
	return channel{"ntfy", []job{func(ctx context.Context) error {
		return s.post(ctx, target, body, h, timeout)
	}}}
}

// ntfyActions builds the short format of the Actions header.
func ntfyActions(actions []config.NtfyAction) string {
	quote := func(s string) string {
		if !strings.ContainsAny(s, ",;") {
			return s
		}
		q := "'"
		if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
			q = `"`
		}
		return q + strings.ReplaceAll(s, q, `\`+q) + q
	}
	var out []string
	for _, a := range actions {
		parts := []string{a.Action, quote(a.Label)}
		pairs := func(prefix string, m map[string]string) {
			for _, k := range slices.Sorted(maps.Keys(m)) {
				parts = append(parts, prefix+"."+k+"="+quote(m[k]))
			}
		}
		if a.Action != "broadcast" {
			parts = append(parts, quote(a.URL))
		}
		if a.Method != "" && a.Method != "POST" {
			parts = append(parts, "method="+quote(a.Method))
		}
		pairs("headers", a.Headers)
		if a.Body != nil {
			parts = append(parts, "body="+quote(*a.Body))
		}
		if a.Intent != "" && a.Intent != "io.heckel.ntfy.USER_ACTION" {
			parts = append(parts, "intent="+quote(a.Intent))
		}
		pairs("extras", a.Extras)
		if a.Clear {
			parts = append(parts, "clear=true")
		}
		out = append(out, strings.Join(parts, ", "))
	}
	return strings.Join(out, ";")
}

func (s *Sender) webhook(set config.Settings, msg Message) channel {
	payload := map[string]any{"title": msg.Title, "message": msg.Body}
	if msg.Info != nil {
		orEmpty := func(m map[string]any) map[string]any {
			if m == nil {
				return map[string]any{}
			}
			return m
		}
		payload["info_fields"] = msg.Info
		payload["log_fields"] = map[string]any{
			"json_fields": orEmpty(msg.JSONFields), "regex_fields": orEmpty(msg.RegexFields),
		}
	}
	body, err := json.Marshal(payload)
	h := http.Header{"Content-Type": {"application/json"}}
	for k, v := range set.WebhookHeaders {
		h.Set(k, v)
	}
	target := config.Val(set.WebhookURL)
	return channel{"webhook", []job{func(ctx context.Context) error {
		if err != nil {
			return permanent{err}
		}
		return s.post(ctx, target, string(body), h, 15*time.Second)
	}}}
}
