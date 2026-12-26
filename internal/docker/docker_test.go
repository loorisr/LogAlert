package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func frame(stream byte, payload string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(payload)))
	return append(h, payload...)
}

func read(t *testing.T, data []byte, tty bool) (lines []string) {
	t.Helper()
	if err := readLogs(bytes.NewReader(data), tty, func(ts time.Time, l string) {
		lines = append(lines, ts.Format("05.999")+" "+l)
	}); err != nil {
		t.Fatal(err)
	}
	return lines
}

const day = "2026-01-02T03:04:"

func TestReadFramedLogs(t *testing.T) {
	var b bytes.Buffer
	b.Write(frame(1, day+"01.5Z hello\n"))
	b.Write(frame(1, day+"02Z "+strings.Repeat("a", 16384)))
	b.Write(frame(2, day+"03Z on stderr\r\n"))
	b.Write(frame(1, day+"04Z bbb\n"))
	b.Write(frame(2, day+"05Z \xff\xfe bad utf8\n"))
	b.Write(frame(1, day+"06Z \n"))
	b.Write(frame(1, day+"07Z no newline"))
	want := []string{"01.5 hello", "03 on stderr", "02 " + strings.Repeat("a", 16384) + "bbb", "05 \uFFFD bad utf8", "06 ", "07 no newline"}
	if got := read(t, b.Bytes(), false); !slices.Equal(got, want) {
		t.Errorf("got %.200q", got)
	}
	// A cut stream is not an error, garbage is.
	if got := read(t, b.Bytes()[:20], false); len(got) != 0 {
		t.Errorf("got %q", got)
	}
	if readLogs(strings.NewReader("not a framed stream"), false, func(time.Time, string) {}) == nil {
		t.Error("garbage accepted")
	}
}

func TestReadTerminalLogs(t *testing.T) {
	long := strings.Repeat("x", 100_000)
	data := day + "01Z hello\r\n" + day + "02Z " + long + "\r\n" + day + "03Z end"
	want := []string{"01 hello", "02 " + long, "03 end"}
	if got := read(t, []byte(data), true); !slices.Equal(got, want) {
		t.Errorf("got %.200q", got)
	}
}

func TestVeryLongLineIsSplit(t *testing.T) {
	var b bytes.Buffer
	for range 100 {
		b.Write(frame(1, day+"01Z "+strings.Repeat("a", 16384)))
	}
	b.Write(frame(1, day+"01Z \n"))
	total := 0
	if err := readLogs(&b, false, func(_ time.Time, l string) { total += len(l) }); err != nil || total != 100*16384 {
		t.Errorf("%d bytes, error %v", total, err)
	}
}

func TestClient(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.String())
		switch r.URL.Path {
		case "/_ping":
			w.Header().Set("Api-Version", "1.41")
			w.Header().Set("Date", time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat))
		case "/v1.41/containers/web/json":
			fmt.Fprint(w, `{"Id":"abc","Name":"/web","State":{"Running":true,"StartedAt":"2026-01-02T03:04:05.6Z"},"Config":{"Image":"nginx","Labels":{"a":"b"}}}`)
		case "/v1.41/containers/nope/json":
			w.WriteHeader(404)
			fmt.Fprint(w, `{"message":"No such container: nope"}`)
		case "/v1.41/containers/x/logs":
			_, _ = w.Write(frame(1, day+"01Z old\n"))
			_, _ = w.Write(frame(1, day+"02Z new\n"))
		default:
			w.WriteHeader(403)
			fmt.Fprint(w, "<html><body>Forbidden</body></html>")
		}
	}))
	defer srv.Close()
	c, err := New("tcp://"+strings.TrimPrefix(srv.URL, "http://"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(c.Now()); d > -59*time.Minute || d < -61*time.Minute {
		t.Errorf("clock skew: %v", d)
	}
	got, err := c.Inspect(ctx, "web")
	if err != nil || got.Name != "web" || got.ID != "abc" || got.Config.Labels["a"] != "b" || got.State.StartedAt.Second() != 5 {
		t.Errorf("got %+v, %v", got, err)
	}
	if _, err := c.Inspect(ctx, "nope"); !IsNotFound(err) || !strings.Contains(err.Error(), "No such container") {
		t.Errorf("got %v", err)
	}
	if _, err := c.Info(ctx); !IsForbidden(err) || strings.Contains(err.Error(), "html") {
		t.Errorf("got %v", err)
	}
	var lines []string
	since := time.Date(2026, 1, 2, 3, 4, 2, 0, time.UTC)
	if err := c.Logs(ctx, "x", LogOptions{Since: since}, func(_ time.Time, l string) { lines = append(lines, l) }); err != nil || !slices.Equal(lines, []string{"new"}) {
		t.Errorf("got %q, %v", lines, err)
	}
	if last := requests[len(requests)-1]; !strings.Contains(last, "since=1767323042.000000000") {
		t.Errorf("got %s", last)
	}
}

func TestNew(t *testing.T) {
	for _, bad := range []string{"ssh://host", "tcp://", "nothing", "://"} {
		if _, err := New(bad, ""); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for in, want := range map[string]string{"1.24": "/v1.24", "1.99": "/v1.57", "": "", "2.0": ""} {
		if got := apiVersion(in); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
	if _, err := New("unix:///nope.sock", ""); err != nil {
		t.Error(err)
	}
	c, _ := New("unix:///nope.sock", "")
	if c.Connect(context.Background()) == nil {
		t.Error("expected an error")
	}
	dir := t.TempDir()
	for _, f := range []string{"ca.pem", "cert.pem", "key.pem"} {
		if err := os.WriteFile(dir+"/"+f, []byte("junk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := New("tcp://host:2376", dir); err == nil {
		t.Error("broken certificates ignored")
	}
}

func FuzzReadLogs(f *testing.F) {
	f.Add(frame(1, day+"01Z hello\n"), false)
	f.Add([]byte(day+"01Z hello\r\n"), true)
	f.Fuzz(func(t *testing.T, data []byte, tty bool) {
		_ = readLogs(bytes.NewReader(data), tty, func(time.Time, string) {})
	})
}

func TestClockSkew(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, "2026-01-02T03:04:"+s+"Z")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		date, sent, received string
		want                 time.Duration
	}{
		{"10", "10.1", "10.2", 0},
		{"10", "10.99", "11.2", 0}, // answered just before the next second
		{"10", "09.9", "10.1", 0},
		{"15", "10", "10.5", 4500 * time.Millisecond},
		{"05", "10", "10.5", -4 * time.Second},
	} {
		if got := clockSkew(at(c.date), at(c.sent), at(c.received)); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}
