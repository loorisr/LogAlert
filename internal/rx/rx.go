// Package rx compiles Python-flavoured regular expressions. Go's linear-time
// engine is used whenever it accepts the pattern; look-around, backreferences
// and the like fall back to a backtracking engine with a time limit.
package rx

import (
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"
)

const matchTimeout = 500 * time.Millisecond

type Regex struct {
	fast *regexp.Regexp
	slow *regexp2.Regexp
}

type key struct {
	pattern    string
	ignoreCase bool
}

// cache shares compiled expressions between the containers using them.
var cache sync.Map // key -> *Regex

func Compile(pattern string, ignoreCase bool) (*Regex, error) {
	k := key{pattern, ignoreCase}
	if re, ok := cache.Load(k); ok {
		return re.(*Regex), nil
	}
	re, err := compile(pattern, ignoreCase)
	if err == nil {
		cache.Store(k, re)
	}
	return re, err
}

func compile(pattern string, ignoreCase bool) (*Regex, error) {
	fastPattern := strings.ReplaceAll(pattern, `\Z`, `\z`)
	if ignoreCase {
		fastPattern = "(?i)" + fastPattern
	}
	if re, err := regexp.Compile(fastPattern); err == nil {
		return &Regex{fast: re}, nil
	}
	opts := regexp2.RE2
	if ignoreCase {
		opts |= regexp2.IgnoreCase
	}
	re, err := regexp2.Compile(pattern, opts)
	if err != nil {
		return nil, err
	}
	re.MatchTimeout = matchTimeout
	return &Regex{slow: re}, nil
}

func (r *Regex) Match(s string) bool {
	if r.fast != nil {
		return r.fast.MatchString(s)
	}
	ok, err := r.slow.MatchString(s)
	if err != nil {
		slog.Warn("regex evaluation aborted", "regex", r.slow.String(), "error", err)
	}
	return ok
}

// Groups returns the named groups of the first match; groups that did not
// take part in the match are nil.
func (r *Regex) Groups(s string) map[string]any {
	out := map[string]any{}
	if r.fast != nil {
		m := r.fast.FindStringSubmatchIndex(s)
		for i, name := range r.fast.SubexpNames() {
			if m == nil || name == "" {
				continue
			}
			if m[2*i] < 0 {
				out[name] = nil
			} else {
				out[name] = s[m[2*i]:m[2*i+1]]
			}
		}
		return out
	}
	m, err := r.slow.FindStringMatch(s)
	if err != nil || m == nil {
		return out
	}
	for i := range m.GroupCount() {
		g := m.GroupByNumber(i)
		if g == nil || g.Name == "" || isNumber(g.Name) {
			continue
		}
		if len(g.Captures) == 0 {
			out[g.Name] = nil
		} else {
			out[g.Name] = g.String()
		}
	}
	return out
}

func isNumber(s string) bool {
	return strings.Trim(s, "0123456789") == ""
}
