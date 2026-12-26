package logproc

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/loorisr/logalert/internal/config"
)

var quiet = slog.New(slog.DiscardHandler)

func target(t *testing.T, yaml string) (*config.Target, bool) {
	t.Helper()
	c, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return c.Resolve(config.Container{Name: "web"}, "h").Target, c.App.MultiLineEntries
}

type result struct {
	Entry    string
	Keywords []string
	Cooldown int
	Topic    string
	Matches  int
	Lines    int
}

func summary(m Match) result {
	r := result{
		Entry: m.Entry, Keywords: m.Keywords,
		Cooldown: config.Val(m.Settings.TriggerCooldown), Topic: config.Val(m.Settings.NtfyTopic),
	}
	if m.Buffer != nil {
		r.Matches, r.Lines = m.Buffer.Matches, m.Buffer.Lines
	}
	return r
}

// testdata/loggifly.json holds the matches found by LoggiFly 2.2.0.
func TestSameAsLoggiFly(t *testing.T) {
	data, err := os.ReadFile("testdata/loggifly.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, YAML, Tail string
		Lines            []string
		Matches          []result
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			var got []result
			p := New(quiet, func(m Match) { got = append(got, summary(m)) })
			p.Configure(target(t, c.YAML))
			p.Learn(c.Tail)
			for _, l := range c.Lines {
				p.Line(l)
			}
			p.Flush()
			if !reflect.DeepEqual(got, c.Matches) {
				g, _ := json.MarshalIndent(got, "", " ")
				w, _ := json.MarshalIndent(c.Matches, "", " ")
				t.Errorf("--- got\n%s\n--- want\n%s", g, w)
			}
		})
	}
}

// play sends "line" entries and waits for durations, in fake time.
func play(t *testing.T, yaml string, steps ...any) (got []string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		p := New(quiet, func(m Match) {
			s := fmt.Sprintf("%v %s", time.Since(start).Round(time.Second), strings.ReplaceAll(m.Entry, "\n", "|"))
			if m.Buffer != nil {
				s += fmt.Sprintf(" (%d in %ds)", m.Buffer.Matches, m.Buffer.Seconds)
			}
			got = append(got, s)
		})
		p.Configure(target(t, yaml))
		for _, s := range steps {
			switch v := s.(type) {
			case string:
				p.Line(v)
			case time.Duration:
				time.Sleep(v)
				synctest.Wait()
			}
		}
	})
	return got
}

const base = "settings: {multi_line_entries: false}\ncontainers: {rules: [{container_name: web, keywords: [%s]}]}"

func TestTiming(t *testing.T) {
	s := time.Second
	for _, c := range []struct {
		name, keyword string
		steps         []any
		want          []string
	}{
		{"cooldown", "{keyword: err, trigger_cooldown: 10}",
			[]any{"err 1", 5 * s, "err 2", 6 * s, "err 3"}, []string{"0s err 1", "11s err 3"}},
		{"trigger_on", "{keyword: err, trigger_on: {count: 3, timeframe: 10}}",
			[]any{"err 1", 6 * s, "err 2", 6 * s, "err 3", s, "err 4", "err 5", "err 6", "err 7"}, []string{"13s err 4", "13s err 7"}},
		{"buffer", "{keyword: err, buffer: {seconds: 10}}",
			[]any{"err 1", 3 * s, "x", "err 2", 8 * s, "err 3", 10 * s}, []string{"10s err 1|err 2 (2 in 10s)", "21s err 3 (1 in 10s)"}},
		{"buffer all", "{keyword: err, buffer: {seconds: 10, mode: all, max_lines: 3}}",
			[]any{"x", "err 1", 2 * s, "x", "y", "z", 20 * s}, []string{"2s err 1|x|y (1 in 2s)"}},
		{"cooldown starts at the end of the buffer", "{keyword: err, trigger_cooldown: 10, buffer: {seconds: 5}}",
			[]any{"err 1", 12 * s, "err 2", 4 * s, "err 3", 10 * s}, []string{"5s err 1 (1 in 5s)", "21s err 3 (1 in 5s)"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := play(t, fmt.Sprintf(base, c.keyword), c.steps...); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestMultiLineEntryIsFlushedWhenIdle(t *testing.T) {
	var steps []any
	for i := range 10 {
		steps = append(steps, fmt.Sprintf("2026-01-02 03:04:%02d INFO start", i))
	}
	steps = append(steps, 5*time.Second, "2026-01-02 03:05:00 ERROR boom", 500*time.Millisecond, "  at line 1", 900*time.Millisecond, "  at line 2", 5*time.Second, "late")
	got := play(t, "containers: {rules: [{container_name: web, keywords: [boom, late]}]}", append(steps, 3*time.Second)...)
	want := []string{"7s 2026-01-02 03:05:00 ERROR boom|  at line 1|  at line 2", "12s late"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestReconfigureKeepsState(t *testing.T) {
	n := 0
	p := New(quiet, func(Match) { n++ })
	yaml := fmt.Sprintf(base, "{keyword: err, trigger_cooldown: 100}")
	p.Configure(target(t, yaml))
	p.Line("err")
	p.Configure(target(t, yaml))
	p.Line("err")
	if n != 1 {
		t.Errorf("cooldown lost: %d triggers", n)
	}
}

func TestGroupsOfAllMatches(t *testing.T) {
	var got map[string]any
	p := New(quiet, func(m Match) { got = m.Groups })
	p.Configure(target(t, fmt.Sprintf(base, `{all_of: [{regex: "user (?P<user>\\w+)"}, {regex: "ip (?P<ip>\\S+)"}]}`)))
	p.Line("user bob ip 1.2.3.4")
	if !reflect.DeepEqual(got, map[string]any{"user": "bob", "ip": "1.2.3.4"}) {
		t.Errorf("got %v", got)
	}
}

func BenchmarkLine(b *testing.B) {
	c, err := config.Parse([]byte("containers: {rules: [{container_name: web, keywords: [error, fatal, panic, {regex: 'login.*failed'}]}]}"))
	if err != nil {
		b.Fatal(err)
	}
	p := New(quiet, func(Match) {})
	p.Configure(c.Resolve(config.Container{Name: "web"}, "h").Target, true)
	for i := range 400 {
		p.Line(fmt.Sprintf("2026-01-02T03:04:05.%06dZ INFO request handled", i))
	}
	b.ReportAllocs()
	for b.Loop() {
		p.Line("2026-01-02T03:04:05.123456Z INFO GET /api/items/42 200 12ms user-agent=Mozilla/5.0")
	}
}
