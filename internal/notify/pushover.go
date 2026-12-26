package notify

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	pushoverTitleLimit   = 250
	pushoverMessageLimit = 1024
)

// pushover is pover://USER@TOKEN[/device...][/#group...]?priority=&sound=...
type pushover struct {
	token      string
	recipients []pushoverRecipient
	options    map[string]string
	split      bool
}

type pushoverRecipient struct{ user, device string }

var (
	pushoverKey    = regexp.MustCompile(`^[A-Za-z0-9]+$`)
	pushoverDevice = regexp.MustCompile(`^[A-Za-z0-9_-]{1,25}$`)
	pushoverGroup  = regexp.MustCompile(`^#[A-Za-z0-9]+$`)
)

func parsePushover(p parts) (*pushover, error) {
	if p.user == "" {
		return nil, errors.New("missing user key, expected pover://USER_KEY@API_TOKEN")
	}
	if p.host == "" {
		return nil, errors.New("missing API token, expected pover://USER_KEY@API_TOKEN")
	}
	if !pushoverKey.MatchString(p.user) || !pushoverKey.MatchString(p.host) {
		return nil, errors.New("the user key or the API token contains invalid characters")
	}
	t := &pushover{token: p.host, options: map[string]string{}}

	var devices []string
	for _, d := range append(p.path, list(p.query["to"])...) {
		switch {
		case pushoverGroup.MatchString(d):
			t.recipients = append(t.recipients, pushoverRecipient{user: d[1:]})
		case pushoverDevice.MatchString(d):
			devices = append(devices, d)
		default:
			return nil, errors.New("invalid device or group name")
		}
	}
	if len(devices) > 0 || len(t.recipients) == 0 {
		t.recipients = append(t.recipients, pushoverRecipient{p.user, strings.Join(devices, ",")})
	}

	priority, ok := map[string]string{
		"": "0", "low": "-2", "moderate": "-1", "normal": "0", "high": "1", "emergency": "2",
		"-2": "-2", "-1": "-1", "0": "0", "1": "1", "2": "2",
	}[strings.ToLower(p.query["priority"])]
	if !ok {
		return nil, errors.New("priority must be low, moderate, normal, high, emergency or -2 to 2")
	}
	t.options["priority"] = priority
	if priority == "2" {
		number := func(def, low, high int, keys ...string) (string, bool) {
			for _, k := range keys {
				if v := p.query[k]; v != "" {
					n, err := strconv.Atoi(v)
					return v, err == nil && n >= low && n <= high
				}
			}
			return strconv.Itoa(def), true
		}
		var okRetry, okExpire bool
		t.options["retry"], okRetry = number(900, 30, 10800, "interval", "retry")
		t.options["expire"], okExpire = number(3600, 0, 10800, "expire")
		if !okRetry || !okExpire {
			return nil, errors.New("interval must be at least 30 and expire at most 10800 seconds")
		}
	}
	for _, k := range []string{"sound", "url", "url_title"} {
		if v := p.query[k]; v != "" {
			t.options[k] = v
		}
	}
	if strings.EqualFold(p.query["format"], "html") {
		t.options["html"] = "1"
	}
	t.split = strings.EqualFold(p.query["overflow"], "split")
	return t, nil
}

func (t *pushover) channel(s *Sender, msg Message) channel {
	title := cut(msg.Title, pushoverTitleLimit)
	texts := []string{cut(msg.Body, pushoverMessageLimit)}
	if t.split {
		texts = split(msg.Body, pushoverMessageLimit)
	}
	c := channel{name: "pushover"}
	for _, r := range t.recipients {
		for _, text := range texts {
			form := url.Values{"token": {t.token}, "user": {r.user}, "title": {title}, "message": {text}}
			if text == "" {
				form.Set("message", title) // Pushover refuses empty messages
			}
			if r.device != "" {
				form.Set("device", r.device)
			}
			for k, v := range t.options {
				form.Set(k, v)
			}
			body := form.Encode()
			c.jobs = append(c.jobs, func(ctx context.Context) error {
				return s.post(ctx, s.pushoverURL, body,
					http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, 15*time.Second)
			})
		}
	}
	return c
}

func cut(s string, limit int) string {
	if r := []rune(s); len(r) > limit {
		return strings.TrimSpace(string(r[:limit-1])) + "…"
	}
	return s
}

// split cuts a text in pieces, preferably at line breaks or spaces.
func split(s string, limit int) []string {
	var out []string
	r := []rune(s)
	for len(r) > limit {
		end := limit
		for _, sep := range []string{"\n", " "} {
			if i := strings.LastIndex(string(r[:limit]), sep); i > 0 {
				if n := len([]rune(string(r[:limit])[:i])); n > limit/2 {
					end = n
					break
				}
			}
		}
		if text := strings.TrimSpace(string(r[:end])); text != "" {
			out = append(out, text)
		}
		r = r[end:]
	}
	if text := strings.TrimSpace(string(r)); text != "" || len(out) == 0 {
		out = append(out, text)
	}
	return out
}
