package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loorisr/logalert/internal/config"
)

var quiet = slog.New(slog.DiscardHandler)

func TestMain(m *testing.M) {
	slog.SetDefault(quiet)
	os.Exit(m.Run())
}

type request struct {
	path   string
	header http.Header
	body   string
}

// recorder is an HTTP server answering with the given codes, then 200.
func recorder(t *testing.T, codes ...int) (*Sender, *httptest.Server, func() []request) {
	t.Helper()
	var mu sync.Mutex
	var got []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		got = append(got, request{r.URL.Path, r.Header, string(body)})
		if len(codes) > 0 {
			w.WriteHeader(codes[0])
			codes = codes[1:]
		}
	}))
	t.Cleanup(srv.Close)
	s := NewSender()
	s.pushoverURL = srv.URL
	s.retryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	return s, srv, func() []request {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// testdata/apprise.json holds what Apprise itself sends for each URL.
type golden struct {
	URL     string
	OK      bool
	Long    bool
	Targets int
	Posts   []map[string]*string
	SMTP    []struct {
		Host  string
		Port  int
		Mode  string
		Login []string
		Mails []struct {
			Sender  string
			To      []string
			From    string `json:"h_from"`
			HTo     string `json:"h_to"`
			HCc     string `json:"h_cc"`
			HReply  string `json:"h_reply"`
			Subject string
		}
	}
}

func TestSameAsApprise(t *testing.T) {
	data, err := os.ReadFile("testdata/apprise.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []golden
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	// Where we do something else on purpose.
	different := map[string]string{
		"/bad device!":               "invalid names are errors, not ignored",
		"to=not-an-email":            "invalid addresses are errors, not ignored",
		"priority=foo":               "invalid priorities are errors, not ignored",
		"interval=5&":                "",
		"retry=60":                   "retry is accepted as an alias of interval",
		"@googlemail.com":            "handled like gmail.com",
		"user=bob@gmail.com&pass=pw": "provider settings are applied here too",
		"bob%40example.com:pw@smtp":  "the sender is the account address, not bob@smtp.example.com",
		"overflow=upstream":          "Pushover refuses longer texts",
	}
next:
	for _, c := range cases {
		for part, why := range different {
			if strings.Contains(c.URL, part) {
				t.Logf("skipping %s: %s", c.URL, why)
				continue next
			}
		}
		if c.Long {
			continue // see TestPushoverLimits
		}
		targets, err := parseApprise(c.URL)
		if (err == nil) != c.OK || len(targets) != c.Targets {
			t.Errorf("%s: %d targets, error %v; want %d, ok %v", c.URL, len(targets), err, c.Targets, c.OK)
			continue
		}
		if len(c.Posts) > 0 {
			comparePushover(t, c)
			continue
		}
		var got, want []string
		for _, target := range targets {
			e := target.(*email)
			for _, to := range e.to {
				rcpt := e.envelope(to)
				slices.Sort(rcpt)
				b, _ := json.Marshal([]any{e.host, e.port, e.mode, login(e), e.from.Address, rcpt, e.from.Name,
					show(to.Name, to.Address), addressSet(addressList(e.cc)), addressSet(addressList(e.reply))})
				got = append(got, string(b))
			}
		}
		for _, s := range c.SMTP {
			for _, m := range s.Mails {
				name, named := strings.CutSuffix(m.From, " <"+m.Sender+">")
				if !named {
					name = ""
				} else if name == "Apprise" {
					name = AppName
				}
				b, _ := json.Marshal([]any{s.Host, s.Port, s.Mode, s.Login, m.Sender, m.To, name,
					m.HTo, addressSet(m.HCc), addressSet(m.HReply)})
				want = append(want, string(b))
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s\n got %s\nwant %s", c.URL, got, want)
		}
	}
}

func login(e *email) []string {
	if e.user == "" || e.pass == "" {
		return nil
	}
	return []string{e.user, e.pass}
}

func show(name, address string) string {
	if name == "" {
		return address
	}
	return name + " <" + address + ">"
}

func addressSet(s string) string {
	l := splitAddresses(strings.NewReplacer("<", "", ">", "").Replace(s))
	slices.Sort(l)
	return strings.Join(l, ",")
}

func comparePushover(t *testing.T, c golden) {
	t.Helper()
	s, _, got := recorder(t)
	if err := s.Send(t.Context(), quiet, config.Settings{AppriseURL: &c.URL}, Message{Title: "Title", Body: "Body line"}); err != nil {
		t.Errorf("%s: %v", c.URL, err)
	}
	normalize := func(m map[string]string) string {
		if m["device"] == "ALL_DEVICES" {
			delete(m, "device")
		}
		if m["sound"] == "pushover" {
			delete(m, "sound") // left out to respect the sound chosen in the app
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	var g, w []string
	for _, r := range got() {
		form, err := url.ParseQuery(r.body)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for k := range form {
			m[k] = form.Get(k)
		}
		g = append(g, normalize(m))
	}
	for _, p := range c.Posts {
		m := map[string]string{}
		for k, v := range p {
			if v != nil {
				m[k] = *v
			}
		}
		w = append(w, normalize(m))
	}
	slices.Sort(g)
	slices.Sort(w)
	if !slices.Equal(g, w) {
		t.Errorf("%s\n got %s\nwant %s", c.URL, g, w)
	}
}

func TestDeliberateDifferences(t *testing.T) {
	get := func(raw string) *email {
		t.Helper()
		l, err := parseApprise(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		return l[0].(*email)
	}
	if e := get("mailtos://bob%40example.com:pw@smtp.example.com/c@d.fr"); e.from.Address != "bob@example.com" {
		t.Errorf("sender: %v", e.from)
	}
	if e := get("mailto://_?user=bob@gmail.com&pass=pw"); e.host != "smtp.gmail.com" || e.mode != modeSTARTTLS || e.user != "bob@gmail.com" {
		t.Errorf("got %+v", e)
	}
	if e := get("mailtos://bob:pw@example.com:465"); e.mode != modeSSL {
		t.Errorf("port 465 needs TLS from the start, got %s", e.mode)
	}
	if e := get("mailtos://bob:abcd efgh#1@gmail.com"); e.pass != "abcd efgh#1" {
		t.Errorf("password: %q", e.pass)
	}
	for _, bad := range []string{"", "nothing", "discord://a/b", "tgram://SECRET/1", "pover://SECRETUSER@TOK EN", "pover://SECRETUSER",
		"mailtos://bob:SECRET@x.fr?mode=zz", "mailtos://bob:SECRET@x.fr?to=@", "pover://a@b, slack://SECRET"} {
		_, err := parseApprise(bad)
		if err == nil {
			t.Errorf("%q accepted", bad)
		} else if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("secret leaked: %v", err)
		}
	}
}

func TestPushoverLimits(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("été 12345\n", 400))
	for overflow, count := range map[string]int{"": 1, "?overflow=split": 4} {
		s, _, got := recorder(t)
		u := "pover://user@token" + overflow
		if err := s.Send(t.Context(), quiet, config.Settings{AppriseURL: &u}, Message{Title: strings.Repeat("é", 300), Body: long}); err != nil {
			t.Fatal(err)
		}
		if len(got()) != count {
			t.Fatalf("%q: %d requests, want %d", overflow, len(got()), count)
		}
		var texts []string
		for _, r := range got() {
			form, _ := url.ParseQuery(r.body)
			if n := len([]rune(form.Get("message"))); n > 1024 || n == 0 {
				t.Errorf("message of %d characters", n)
			}
			if n := len([]rune(form.Get("title"))); n != 250 {
				t.Errorf("title of %d characters", n)
			}
			texts = append(texts, form.Get("message"))
		}
		if overflow != "" && strings.Join(texts, "\n") != long {
			t.Error("text lost while splitting")
		}
	}
}

func TestRetries(t *testing.T) {
	u := "pover://user@token"
	for _, c := range []struct {
		codes    []int
		requests int
		ok       bool
	}{
		{[]int{500, 429}, 3, true},
		{[]int{500, 500, 500}, 3, false},
		{[]int{400}, 1, false},
		{nil, 1, true},
	} {
		s, _, got := recorder(t, c.codes...)
		err := s.Send(t.Context(), quiet, config.Settings{AppriseURL: &u}, Message{Title: "t", Body: "b"})
		if (err == nil) != c.ok || len(got()) != c.requests {
			t.Errorf("%v: %d requests, error %v", c.codes, len(got()), err)
		}
	}
}

func TestErrorsHideURL(t *testing.T) {
	s := NewSender()
	s.retryDelays = nil
	u := "http://127.0.0.1:1/SECRET"
	err := s.Send(t.Context(), quiet, config.Settings{WebhookURL: &u}, Message{})
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("got %v", err)
	}
}

func TestShutdownInterruptsRetries(t *testing.T) {
	s, _, _ := recorder(t, 500, 500, 500)
	s.retryDelays = []time.Duration{time.Hour}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	u := "pover://user@token"
	if s.Send(ctx, quiet, config.Settings{AppriseURL: &u}, Message{Title: "t"}) == nil {
		t.Error("expected an error")
	}
}

func p[T any](v T) *T { return &v }

func TestNtfy(t *testing.T) {
	s, srv, got := recorder(t)
	set := config.Settings{
		NtfyURL: p(srv.URL + "/"), NtfyTopic: p("logs"), NtfyToken: p("tok"), NtfyPriority: p("4"), NtfyTags: p("kite,mag"),
		NtfyClick: p("http://c"), NtfyMarkdown: p(true), NtfyHeaders: map[string]string{"x-custom": "1", "Tags": "mine"},
		NtfyActions: []config.NtfyAction{
			{Action: "view", Label: "Open, now", URL: "http://a/?x=1;2", Clear: true},
			{Action: "http", Label: "L", URL: "http://b", Method: "PUT", Headers: map[string]string{"A": "b,c"}, Body: p("it's; ok")},
			{Action: "broadcast", Label: "B", Intent: "i", Extras: map[string]string{"k": "v"}},
		},
	}
	msg := Message{Title: "Erreur é 🚨", Body: "ligne 1\nligne é 2"}
	if err := s.Send(t.Context(), quiet, set, msg); err != nil {
		t.Fatal(err)
	}
	msg.Attachment = &Attachment{Name: "é.log", Content: "a\nb"}
	msg.Body = strings.Repeat("é", 1500)
	set.NtfyToken, set.NtfyUsername, set.NtfyPassword = nil, p("u"), p("pw")
	if err := s.Send(t.Context(), quiet, set, msg); err != nil {
		t.Fatal(err)
	}
	decode := func(h http.Header, k string) string {
		v, err := new(mime.WordDecoder).DecodeHeader(h.Get(k))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	first, second := got()[0], got()[1]
	for k, v := range map[string]string{
		"Title": "Erreur é 🚨", "Priority": "4", "Tags": "mine", "Click": "http://c", "Markdown": "true",
		"X-Custom": "1", "Authorization": "Bearer tok",
		"Actions": `view, 'Open, now', 'http://a/?x=1;2', clear=true;http, L, http://b, method=PUT, headers.A='b,c', body="it's; ok";broadcast, B, intent=i, extras.k=v`,
	} {
		if g := decode(first.header, k); g != v {
			t.Errorf("%s: got %q, want %q", k, g, v)
		}
	}
	if first.path != "/logs" || first.body != "ligne 1\nligne é 2" {
		t.Errorf("got %+v", first)
	}
	if second.body != "a\nb" || decode(second.header, "Filename") != "é.log" || len([]rune(decode(second.header, "X-Message"))) != 1000 ||
		second.header.Get("Authorization") != "Basic dTpwdw==" {
		t.Errorf("got %+v", second)
	}
	for k := range maps.Keys(second.header) {
		if strings.ContainsAny(second.header.Get(k), "\r\n") {
			t.Errorf("line break in header %s", k)
		}
	}
}

func TestWebhook(t *testing.T) {
	s, srv, got := recorder(t, 204)
	set := config.Settings{WebhookURL: p(srv.URL + "/hook"), WebhookHeaders: map[string]string{"X-A": "b"}}
	err := s.Send(t.Context(), quiet, set, Message{Title: "t", Body: "b <&>", Info: map[string]any{"container": "web"}, JSONFields: map[string]any{"n": json.Number("3")}})
	if err != nil {
		t.Fatal(err)
	}
	r := got()[0]
	var body any
	if err := json.Unmarshal([]byte(r.body), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"title": "t", "message": "b <&>", "info_fields": map[string]any{"container": "web"},
		"log_fields": map[string]any{"json_fields": map[string]any{"n": 3.0}, "regex_fields": map[string]any{}}}
	if !reflect.DeepEqual(body, want) || r.header.Get("X-A") != "b" || r.header.Get("Content-Type") != "application/json" {
		t.Errorf("got %v, headers %v", body, r.header)
	}
}

func TestOneBrokenChannelDoesNotStopTheOthers(t *testing.T) {
	s, srv, got := recorder(t)
	bad := "http://127.0.0.1:1/x"
	err := s.Send(t.Context(), quiet, config.Settings{
		WebhookURL: &bad, NtfyURL: &srv.URL, NtfyTopic: p("t"), AppriseURL: p("slack://nope, pover://u@t"),
	}, Message{Title: "t", Body: "b"})
	if err == nil || len(got()) != 2 {
		t.Errorf("%d requests, error %v", len(got()), err)
	}
}

func TestOliveTin(t *testing.T) {
	exit := 0
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, r.URL.Path+" "+r.Header.Get("Cookie")+" "+string(body))
		switch r.URL.Path {
		case "/api/LocalUserLogin":
			http.SetCookie(w, &http.Cookie{Name: "olivetin-sid-local", Value: "abc"})
		case "/api/StartActionAndWait":
			_ = json.NewEncoder(w).Encode(map[string]any{"logEntry": map[string]any{
				"actionTitle": "Backup", "actionIcon": "&#x1F4BE;", "output": "done", "executionStarted": true,
				"executionFinished": true, "blocked": false, "exitCode": exit}})
		}
	}))
	defer srv.Close()
	set := config.Settings{OliveTinURL: p(srv.URL), OliveTinUsername: p("u"), OliveTinPassword: p("pw")}
	action := config.OliveTinAction{ID: "backup", Arguments: []config.OliveTinArgument{{Name: "n", Value: "v"}}}
	title, body, err := NewSender().RunOliveTin(t.Context(), set, action)
	if err != nil || title != "Olivetin Action '💾 Backup' was run successfully" || body != "Output:\ndone" {
		t.Errorf("got %q %q %v", title, body, err)
	}
	want := []string{`/api/LocalUserLogin  {"password":"pw","username":"u"}`,
		`/api/StartActionAndWait olivetin-sid-local=abc {"actionId":"backup","arguments":[{"name":"n","value":"v"}]}`}
	if !slices.Equal(calls, want) {
		t.Errorf("got %q", calls)
	}
	exit = 2
	if title, _, _ := NewSender().RunOliveTin(t.Context(), set, action); !strings.HasSuffix(title, "failed") {
		t.Errorf("got %q", title)
	}
}

func TestCheck(t *testing.T) {
	if err := Check(config.Settings{AppriseURL: p("pover://a@b"), NtfyURL: p("https://ntfy.sh")}); err != nil {
		t.Error(err)
	}
	if Check(config.Settings{WebhookURL: p("example.com/x")}) == nil || Check(config.Settings{AppriseURL: p("x")}) == nil {
		t.Error("invalid URL accepted")
	}
	if !errors.As(error(permanent{errors.New("x")}), new(permanent)) {
		t.Error("permanent")
	}
}
