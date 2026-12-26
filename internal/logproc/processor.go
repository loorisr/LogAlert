// Package logproc turns the raw lines of a container into log entries, looks
// for the configured keywords and decides when a trigger fires.
package logproc

import (
	"encoding/json"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/loorisr/logalert/internal/config"
	"github.com/loorisr/logalert/internal/rx"
)

const (
	learningLines = 300         // lines examined to find the entry pattern
	idleFlush     = time.Second // an entry is complete after this silence
	maxEntrySize  = 1 << 20     // longer multi-line entries are cut
	minStartLines = 5           // a pattern must match more lines than this
	minStartRatio = 0.075       // and more than this share of the lines
)

// Match is a trigger that fired.
type Match struct {
	Trigger  config.Trigger  // settings of the keyword(s) that matched
	Settings config.Settings // the same, on top of the container settings
	Keywords []string        // as displayed in notifications
	Entry    string
	Groups   map[string]any // named groups of the matching regexes
	Buffer   *BufferInfo    // nil without `buffer`
}

type BufferInfo struct {
	Matches, Seconds, Lines int
}

type matcher struct {
	keyword string // lower case
	regex   *rx.Regex
}

func (m matcher) match(line, lower string) bool {
	if m.regex != nil {
		return m.regex.Match(line)
	}
	return strings.Contains(lower, m.keyword)
}

type rule struct {
	cfg       config.Trigger
	id        string // cooldown key: the keyword itself
	label     string
	all       []matcher
	ignore    []matcher
	cooldown  int
	merge     bool
	buffer    *config.Buffer
	bufferKey string
}

type matchBuffer struct {
	rule    *rule
	lines   []string
	matches int
	started time.Time
	timer   *time.Timer
}

type Processor struct {
	log  *slog.Logger
	emit func(Match)

	mu      sync.Mutex
	target  *config.Target
	rules   []*rule
	tracker *Tracker
	buffers map[string]*matchBuffer

	multiLine bool
	seen      int   // lines examined so far
	counts    []int // matches per start pattern
	starts    []int // patterns in use
	entry     []string
	entrySize int
	lastLine  time.Time
	timer     *time.Timer
}

// New returns a processor calling emit for each trigger that fires. emit must
// not block.
func New(log *slog.Logger, emit func(Match)) *Processor {
	return &Processor{
		log: log, emit: emit, tracker: NewTracker(),
		buffers: map[string]*matchBuffer{}, counts: make([]int, len(startPatterns())),
	}
}

// Configure sets or replaces the configuration; cooldowns, the detected log
// format and running buffers are kept.
func (p *Processor) Configure(target *config.Target, multiLine bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !multiLine {
		p.flushEntry()
	}
	p.multiLine, p.target, p.rules = multiLine, target, nil

	caseSensitive := func(s *bool) bool { return s == nil || *s }
	for _, t := range target.Keywords {
		eff := config.Merge(t.Settings, target.Settings)
		r := &rule{
			cfg: t, cooldown: config.Val(eff.TriggerCooldown), merge: config.Val(eff.MergeMatches),
		}
		members := t.AllOf
		switch {
		case t.Regex != "":
			members = []config.Matcher{{Regex: t.Regex}}
			r.id, r.label = t.Regex, "Regex: "+t.Regex
			if config.Val(eff.HideFullRegex) {
				r.label = "Regex-Pattern"
			}
		case t.Keyword != "":
			members = []config.Matcher{{Keyword: t.Keyword}}
			r.id, r.label = t.Keyword, t.Keyword
		default:
			var names []string
			for _, m := range t.AllOf {
				names = append(names, m.Keyword+m.Regex)
			}
			r.id = "all_of\x00" + strings.Join(names, "\x00")
			r.label = strings.Join(names, " + ")
		}
		var ok bool
		if r.all, ok = p.compile(members, caseSensitive(eff.RegexCaseSensitive)); !ok || len(r.all) == 0 {
			continue
		}
		r.ignore, _ = p.compile(eff.IgnoreKeywords, caseSensitive(target.RegexCaseSensitive))
		if b := eff.Buffer; b != nil && b.Seconds > 0 {
			key, _ := json.Marshal(b)
			r.buffer, r.bufferKey = b, t.Key()+string(key)
		}
		p.rules = append(p.rules, r)
	}
}

func (p *Processor) compile(list []config.Matcher, caseSensitive bool) (out []matcher, ok bool) {
	ok = true
	for _, m := range list {
		if m.Regex == "" {
			out = append(out, matcher{keyword: strings.ToLower(m.Keyword)})
			continue
		}
		re, err := rx.Compile(m.Regex, !caseSensitive)
		if err != nil {
			p.log.Error("ignoring invalid regex", "regex", m.Regex, "error", err)
			ok = false
			continue
		}
		out = append(out, matcher{regex: re})
	}
	return out, ok
}

// Learn examines past log lines to find out how entries start.
func (p *Processor) Learn(tail string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.multiLine {
		return
	}
	for _, line := range strings.Split(tail, "\n") {
		if line = strings.TrimSpace(StripANSI(line)); line != "" {
			p.learn(line)
		}
	}
}

func (p *Processor) learn(line string) {
	p.seen++
	patterns := startPatterns()
	for i, re := range patterns {
		if re.MatchString(line) {
			p.counts[i]++
			break
		}
	}
	threshold := max(minStartLines, int(float64(p.seen)*minStartRatio))
	for i, n := range p.counts {
		if n > threshold && !slices.Contains(p.starts, i) {
			p.starts = append(p.starts, i)
			p.log.Debug("log entry pattern found", "pattern", patterns[i].String())
		}
	}
	if p.seen == learningLines && len(p.starts) == 0 {
		p.log.Info("no log entry pattern found, every line is an entry")
	}
}

// Line processes one line of log.
func (p *Processor) Line(raw string) {
	raw = StripANSI(raw)
	line := strings.TrimSpace(raw)
	if line == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.multiLine && p.seen < learningLines {
		p.learn(line)
	}
	if !p.multiLine || len(p.starts) == 0 {
		p.search(line)
		return
	}
	if len(p.entry) > 0 && (p.entrySize > maxEntrySize || p.startsEntry(line)) {
		p.flushEntry()
	}
	if len(p.entry) > 0 {
		line = strings.TrimRightFunc(raw, unicode.IsSpace) // keep the indentation of stack traces
	}
	p.entry = append(p.entry, line)
	p.entrySize += len(line)
	p.lastLine = time.Now()
	if p.timer == nil {
		p.timer = time.AfterFunc(idleFlush, p.idle)
	}
}

func (p *Processor) startsEntry(line string) bool {
	for _, i := range p.starts {
		if startPatterns()[i].MatchString(line) {
			return true
		}
	}
	return false
}

func (p *Processor) idle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.timer == nil {
		return
	}
	if wait := idleFlush - time.Since(p.lastLine); wait > 0 {
		p.timer.Reset(wait)
		return
	}
	p.flushEntry()
}

func (p *Processor) flushEntry() {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	if len(p.entry) > 0 {
		entry := strings.Join(p.entry, "\n")
		p.entry, p.entrySize = nil, 0
		p.search(entry)
	}
}

// Flush processes everything that is still pending.
func (p *Processor) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flushEntry()
	running := slices.SortedFunc(maps.Values(p.buffers), func(a, b *matchBuffer) int { return a.started.Compare(b.started) })
	for _, b := range running {
		p.flushBuffer(b)
	}
}

// search looks for the keywords in a complete log entry.
func (p *Processor) search(entry string) {
	lower := strings.ToLower(entry)
	var merged []*rule
	for _, r := range p.rules {
		if !r.matches(entry, lower) {
			if r.buffer != nil && r.buffer.Mode == "all" {
				p.appendBuffer(r, entry, false)
			}
			continue
		}
		if r.buffer != nil && p.appendBuffer(r, entry, true) {
			continue
		}
		if !p.tracker.Allow(r.id, r.cooldown, r.cfg.TriggerOn) {
			p.log.Debug("keyword found but on cooldown or below trigger_on", "keyword", r.label)
			continue
		}
		if r.buffer != nil {
			p.startBuffer(r, entry)
			continue
		}
		p.tracker.Fired(r.id)
		if r.merge {
			merged = append(merged, r)
		} else {
			p.fire(entry, nil, r)
		}
	}
	if len(merged) > 0 {
		p.fire(entry, nil, merged...)
	}
}

func (r *rule) matches(entry, lower string) bool {
	for _, m := range r.all {
		if !m.match(entry, lower) {
			return false
		}
	}
	for _, m := range r.ignore {
		if m.match(entry, lower) {
			return false
		}
	}
	return true
}

func (p *Processor) startBuffer(r *rule, entry string) {
	b := &matchBuffer{rule: r, lines: []string{entry}, matches: 1, started: time.Now()}
	p.buffers[r.bufferKey] = b
	if r.buffer.MaxLines == 1 {
		p.flushBuffer(b)
		return
	}
	b.timer = time.AfterFunc(time.Duration(r.buffer.Seconds)*time.Second, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.flushBuffer(b)
	})
}

// appendBuffer reports whether a buffer was running for this rule.
func (p *Processor) appendBuffer(r *rule, entry string, matching bool) bool {
	b := p.buffers[r.bufferKey]
	if b == nil {
		return false
	}
	b.lines = append(b.lines, entry)
	if matching {
		b.matches++
	}
	if n := b.rule.buffer.MaxLines; n > 0 && len(b.lines) >= n {
		p.flushBuffer(b)
	}
	return true
}

func (p *Processor) flushBuffer(b *matchBuffer) {
	key := b.rule.bufferKey
	if p.buffers[key] != b {
		return
	}
	delete(p.buffers, key)
	if b.timer != nil {
		b.timer.Stop()
	}
	p.tracker.Fired(b.rule.id)
	elapsed := max(1, int(math.Ceil(time.Since(b.started).Seconds())))
	p.fire(strings.Join(b.lines, "\n"), &BufferInfo{
		Matches: b.matches, Seconds: min(b.rule.buffer.Seconds, elapsed), Lines: len(b.lines),
	}, b.rule)
}

func (p *Processor) fire(entry string, buffer *BufferInfo, rules ...*rule) {
	m := Match{Entry: entry, Buffer: buffer, Groups: map[string]any{}}
	for i, r := range rules {
		if i == 0 {
			m.Trigger = r.cfg
		} else {
			m.Trigger = config.MergeTriggers(r.cfg, m.Trigger)
		}
		m.Keywords = append(m.Keywords, r.label)
		for _, a := range r.all {
			if a.regex != nil {
				for k, v := range a.regex.Groups(entry) {
					m.Groups[k] = v
				}
			}
		}
	}
	m.Settings = config.Merge(m.Trigger.Settings, p.target.Settings)
	p.emit(m)
}
