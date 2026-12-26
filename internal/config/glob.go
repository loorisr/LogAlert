package config

import (
	"regexp"
	"strings"
)

// Globs is a list of case-sensitive shell patterns: *, ?, [seq] and [!seq].
type Globs []Glob

type Glob struct {
	Pattern string
	re      *regexp.Regexp
}

func NewGlob(pattern string) Glob {
	re, err := regexp.Compile(globToRegex(pattern))
	if err != nil {
		re = regexp.MustCompile(`^` + regexp.QuoteMeta(pattern) + `$`)
	}
	return Glob{pattern, re}
}

func (g Globs) Match(s string) bool {
	for _, p := range g {
		if p.re.MatchString(s) {
			return true
		}
	}
	return false
}

func globToRegex(p string) string {
	var b strings.Builder
	b.WriteString(`(?s)^`)
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '*':
			b.WriteString(`.*`)
		case '?':
			b.WriteByte('.')
		case '[':
			// A ']' directly after '[' or '[!' is part of the set.
			j := i + 1
			if j < len(p) && p[j] == '!' {
				j++
			}
			if j < len(p) && p[j] == ']' {
				j++
			}
			for j < len(p) && p[j] != ']' {
				j++
			}
			if j >= len(p) {
				b.WriteString(`\[`)
				continue
			}
			set := strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`, `^`, `\^`).Replace(p[i+1 : j])
			if strings.HasPrefix(set, "!") {
				set = "^" + set[1:]
			}
			b.WriteString("[" + set + "]")
			i = j
		default:
			// Copy the whole run of ordinary bytes, so UTF-8 stays intact.
			j := i
			for j < len(p) && p[j] != '*' && p[j] != '?' && p[j] != '[' {
				j++
			}
			b.WriteString(regexp.QuoteMeta(p[i:j]))
			i = j - 1
		}
	}
	b.WriteString(`$`)
	return b.String()
}
