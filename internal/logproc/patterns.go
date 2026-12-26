package logproc

import (
	"regexp"
	"sync"
)

const (
	levels = `(?:INFO|ERROR|DEBUG|WARN|WARNING|CRITICAL)`
	months = `(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)`
	zone   = `(?:Z|[\.,]\d{2,6}|[+-]\d{2}:\d{2}| [+-]\d{4})`
	slash  = `\d{1,2}/` + months + `/\d{4}(?::| |/)\d{2}:\d{2}:\d{2}(?:Z||\s[+\-]\d{2}:\d{2}|\s[+\-]\d{4})`
)

// startPatterns recognize the first line of a log entry. They come from
// LoggiFly and are ordered by reliability: the first one that matches counts.
var startPatterns = sync.OnceValue(func() []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range []string{
		// Timestamp and log level.
		`^\[\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:,\d{3})?\] \[` + levels + `\]`,
		`^\d{4}-\d{2}-\d{2}(?:, | )\d{2}:\d{2}:\d{2}(?:,\d{3})? ` + levels,
		// ISO timestamp in brackets.
		`^\[\d{4}-\d{2}-\d{2}(?:T|, | )\d{2}:\d{2}:\d{2}` + zone + `\]`,
		// Month in brackets.
		`^\[` + months + ` \d{1,2}, \d{4} \d{2}:\d{2}:\d{2}\]`,
		`^\[` + slash + `\]`,
		// ISO timestamp without brackets.
		`^\b\d{4}-\d{2}-\d{2}(?:T|, | )\d{2}:\d{2}:\d{2}` + zone + `\b`,
		// Month without brackets.
		`\b` + months + ` \d{1,2}, \d{4} \d{2}:\d{2}:\d{2}\b`,
		`\b` + slash + `\b`,
		`^\[\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}\.\d{2,6}\]`,
		// Log level alone.
		`^\[` + levels + `\]`,
		`^\(` + levels + `\)`,

		// Generic timestamps.
		`\b\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\b`,
		`\b\d{4}-\d{2}-\d{2}(?:T|, | )\d{2}:\d{2}:\d{2}` + zone + `\b`,
		`\b(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01])-\d{4} \d{2}:\d{2}:\d{2}\b`,
		`(?i)\b\d{2}/\d{2}/\d{4}(?:,\s+|:|\s+\])\d{1,2}:\d{2}:\d{2}\s*(?:AM|PM)?\b`,
		`\b\d{10}\.\d+\b`,
		// Log level anywhere.
		`(?i)^` + levels + `(?:\s|:|$)`,
		`(?i)\s` + levels + `(?:\s|:|$)`,
		`(?i)\[` + levels + `\]`,
		`(?i)\(` + levels + `\)`,
		`(?i)\d{2}/\d{2}/\d{4},\s+\d{1,2}:\d{2}:\d{2}\s+(?:AM|PM)`,
	} {
		out = append(out, regexp.MustCompile(p))
	}
	return out
})

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// StripANSI removes terminal color codes.
func StripANSI(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			return ansi.ReplaceAllString(s, "")
		}
	}
	return s
}
