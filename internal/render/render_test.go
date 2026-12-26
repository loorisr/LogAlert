package render

import (
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loorisr/logalert/internal/rx"
)

// testdata/loggifly.json holds titles and messages rendered by LoggiFly 2.2.0.
func TestSameAsLoggiFly(t *testing.T) {
	time.Local = time.UTC
	data, err := os.ReadFile("testdata/loggifly.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden []struct {
		Name    string
		Context struct {
			Event          string
			LogLine        string   `json:"log_line"`
			Keywords       []string `json:"keywords_found"`
			Regex          string
			Hostname       string
			HostIdentifier string `json:"host_identifier"`
			Time           int64
			TriggerOn      *struct{ Count, Timeframe int } `json:"trigger_on"`
			Matches        *int                            `json:"buffer_match_count"`
			Seconds        *int                            `json:"buffer_elapsed_seconds"`
			Lines          *int                            `json:"buffer_line_count"`
			ExitCode       *string                         `json:"exit_code"`
			Signal         *string
			ActionType     string `json:"container_action_type"`
			ActionString   string `json:"container_action_string"`
			ActionTarget   string `json:"container_action_target"`
			ActionMessage  string `json:"container_action_result_message"`
			Source         struct {
				Target    string `json:"target_name"`
				Monitor   string `json:"monitor_type"`
				ID        string `json:"container_id"`
				Container string `json:"container_name"`
				Image     string
				Service   string `json:"service_name"`
				Stack     string `json:"stack_name"`
			} `json:"source_metadata"`
		}
		Cases []struct {
			Template, Title, Message string
			Error                    bool
		}
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	for _, g := range golden {
		in, src := g.Context, g.Context.Source
		c := &Context{
			Event: in.Event, Target: src.Target, HostIdentifier: in.HostIdentifier, Hostname: in.Hostname,
			Swarm: src.Monitor == "swarm", ContainerID: src.ID, ContainerName: src.Container, Image: src.Image,
			Service: src.Service, Stack: src.Stack, Entry: in.LogLine, Keywords: in.Keywords,
			BufferMatches: in.Matches, BufferSeconds: in.Seconds, BufferedLines: in.Lines,
			ExitCode: in.ExitCode, Signal: in.Signal, Time: time.Unix(in.Time, 0),
		}
		if in.TriggerOn != nil {
			c.TriggerCount, c.TriggerTimeframe = &in.TriggerOn.Count, &in.TriggerOn.Timeframe
		}
		if in.ActionMessage != "" {
			c.Action = &Action{in.ActionString, in.ActionType, in.ActionTarget, in.ActionMessage, true}
		}
		if in.Regex != "" {
			re, err := rx.Compile(in.Regex, false)
			if err != nil {
				t.Fatal(err)
			}
			c.Groups = re.Groups(in.LogLine)
		}
		for _, tc := range g.Cases {
			if tc.Error {
				// LoggiFly sends the source of the template instead.
				if got := c.Message(tc.Template); got == tc.Template {
					t.Errorf("%s: %q was not rendered", g.Name, tc.Template)
				}
				continue
			}
			if got := c.Title(tc.Template); got != tc.Title {
				t.Errorf("%s: title %q\n got %q\nwant %q", g.Name, tc.Template, got, tc.Title)
			}
			if got := c.Message(tc.Template); got != tc.Message {
				t.Errorf("%s: message %q\n got %q\nwant %q", g.Name, tc.Template, got, tc.Message)
			}
		}
	}
}

// These log lines make LoggiFly lose the notification.
func TestJSONThatIsNotAnObject(t *testing.T) {
	for _, entry := range []string{`"fatal error"`, `42`, `null`, `["error"]`, `{"a": 1} trailing`, `{"broken`} {
		c := &Context{Target: "web", Entry: entry, Keywords: []string{"x"}}
		if got := c.Message("{{ log_entry }}"); got != entry {
			t.Errorf("%s: got %q", entry, got)
		}
	}
}

func TestBrokenTemplateFallsBackToDefault(t *testing.T) {
	c := &Context{Target: "web", Entry: "boom", Keywords: []string{"x"}}
	if got := c.Message("{{ log_entry | nope }}"); got != "boom" {
		t.Errorf("message: %q", got)
	}
	if got := c.Title("{% if %}"); got != "'x' was found in web" {
		t.Errorf("title: %q", got)
	}
}

func TestDefaultsIsValidJSON(t *testing.T) {
	c := &Context{Target: "web", Entry: "a <b>\n\"c\"", Keywords: []string{"x"}}
	var out map[string]any
	if err := json.Unmarshal([]byte(c.Message("{{ defaults }}")), &out); err != nil || out["log_entry"] != c.Entry {
		t.Errorf("err %v, got %v", err, out)
	}
}

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

func TestCheckTemplate(t *testing.T) {
	if err := CheckTemplate("{{ a.split(' ')[0] }}"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"{{ a", "{% if %}", "{% for x in y %}"} {
		if CheckTemplate(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestClean(t *testing.T) {
	for _, c := range []struct {
		in    string
		limit int
		want  string
	}{
		{" a\\nb ", 0, "a\nb"},
		{"short", 5, "short"},
		{strings.Repeat("é", 50), 40, strings.Repeat("é", 20) + "\n[message shortened]"},
	} {
		if got := Clean(c.in, c.limit); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

func FuzzRewrite(f *testing.F) {
	f.Add("{{ a.split(' ')[0] }}{% raw %}{{ x.upper() }}")
	f.Add("{{ 'x")
	f.Add("{{ (a.b().get([1,{2:3}) }}")
	f.Fuzz(func(t *testing.T, s string) {
		if out := rewriteMethods(s); !strings.Contains(s, "(") && out != s {
			t.Errorf("%q became %q", s, out)
		}
	})
}
