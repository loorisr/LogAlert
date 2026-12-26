package notify

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Only the Apprise services that are implemented natively are supported.
// Their URLs keep the syntax documented by Apprise.

type appriseTarget interface {
	channel(s *Sender, msg Message) channel
}

var urlStart = regexp.MustCompile(`(?:^|[\s,;]+)([A-Za-z0-9]{1,12})://`)

// parseApprise reads one or several URLs separated by commas or spaces. It
// returns the valid ones; errors never show the URL since it holds secrets.
func parseApprise(raw string) ([]appriseTarget, error) {
	var out []appriseTarget
	var errs []error
	starts := urlStart.FindAllStringSubmatchIndex(raw, -1)
	if len(starts) == 0 || starts[0][0] != 0 && strings.TrimSpace(raw[:starts[0][0]]) != "" {
		errs = append(errs, errors.New("not an Apprise URL (expected service://...)"))
	}
	for i, m := range starts {
		end := len(raw)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		scheme, rest := strings.ToLower(raw[m[2]:m[3]]), strings.Trim(raw[m[1]:end], " \t\r\n,;")
		var t appriseTarget
		var err error
		switch scheme {
		case "pover":
			t, err = parsePushover(splitURL(rest))
		case "mailto", "mailtos":
			t, err = parseEmail(splitURL(rest), scheme == "mailtos")
		default:
			err = errors.New("unsupported service: only pover://, mailto:// and mailtos:// are built in; " +
				"ntfy and webhooks have their own settings")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s:// (URL %d): %w", scheme, i+1, err))
			continue
		}
		out = append(out, t)
	}
	return out, errors.Join(errs...)
}

// parts is a URL split without the strictness of net/url: tokens and
// passwords often contain characters that should have been escaped.
type parts struct {
	user, pass, host string
	port             int
	path             []string
	query            map[string]string // lower case keys
	headers          map[string]string // from ?+Name=value
}

func unescape(s string) string {
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s
}

func splitURL(s string) parts {
	p := parts{query: map[string]string{}, headers: map[string]string{}}
	s, query, _ := strings.Cut(s, "?")
	for _, kv := range strings.Split(query, "&") {
		k, v, _ := strings.Cut(kv, "=")
		if name, ok := strings.CutPrefix(unescape(k), "+"); ok && name != "" {
			p.headers[name] = unescape(v)
		} else if k != "" {
			p.query[strings.ToLower(unescape(k))] = strings.TrimSpace(unescape(v))
		}
	}
	authority, path, _ := strings.Cut(s, "/")
	for _, e := range strings.Split(path, "/") {
		if e = strings.TrimSpace(unescape(e)); e != "" {
			p.path = append(p.path, e)
		}
	}
	if i := strings.LastIndex(authority, "@"); i >= 0 {
		user, pass, _ := strings.Cut(authority[:i], ":")
		p.user, p.pass = unescape(user), unescape(pass)
		authority = authority[i+1:]
	}
	p.host = strings.TrimSpace(unescape(authority))
	if i := strings.LastIndex(p.host, ":"); i >= 0 && !strings.HasSuffix(p.host, "]") {
		if port, err := strconv.Atoi(p.host[i+1:]); err == nil {
			p.host, p.port = p.host[:i], port
		}
	}
	return p
}

// list splits comma or space separated values.
func list(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' })
}
