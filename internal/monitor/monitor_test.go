package monitor

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loorisr/logalert/internal/config"
)

// ---- a fake Docker host ---------------------------------------------------------

type line struct {
	at   time.Time
	text string
}

type fakeContainer struct {
	id, name, image string
	labels          map[string]string
	running         bool
	started         time.Time
	logs            []line
	logStatus       int // error returned by /logs
}

type fakeDocker struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	changed    chan struct{} // closed at each change
	containers []*fakeContainer
	events     []map[string]any
	down       bool
	requests   []string
}

func newDocker(t *testing.T) *fakeDocker {
	d := &fakeDocker{t: t, changed: make(chan struct{})}
	d.srv = httptest.NewServer(d)
	t.Cleanup(func() {
		d.srv.CloseClientConnections()
		d.srv.Close()
	})
	return d
}

func (d *fakeDocker) update(fn func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fn()
	close(d.changed)
	d.changed = make(chan struct{})
}

func (d *fakeDocker) find(ref string) *fakeContainer {
	for _, c := range d.containers {
		if c.id == ref || c.name == ref {
			return c
		}
	}
	return nil
}

func (d *fakeDocker) emit(c *fakeContainer, action string, attributes ...string) {
	a := map[string]string{"name": c.name, "image": c.image}
	maps.Copy(a, c.labels)
	for i := 0; i < len(attributes); i += 2 {
		a[attributes[i]] = attributes[i+1]
	}
	now := time.Now()
	d.events = append(d.events, map[string]any{"Type": "container", "Action": action,
		"Actor": map[string]any{"ID": c.id, "Attributes": a}, "time": now.Unix(), "timeNano": now.UnixNano()})
}

func (d *fakeDocker) create(name string, labels map[string]string) *fakeContainer {
	c := &fakeContainer{name: name, image: "nginx:1", labels: labels}
	d.update(func() {
		c.id = fmt.Sprintf("%064x", 0xabc000+len(d.events)*100+len(d.containers))
		d.containers = append(d.containers, c)
		d.emit(c, "create")
	})
	return c
}

func (d *fakeDocker) start(c *fakeContainer, logs ...string) {
	d.update(func() {
		c.running, c.started = true, time.Now()
		for _, l := range logs {
			c.logs = append(c.logs, line{time.Now(), l})
		}
		d.emit(c, "start")
	})
}

func (d *fakeDocker) log(c *fakeContainer, lines ...string) {
	d.update(func() {
		for _, l := range lines {
			c.logs = append(c.logs, line{time.Now(), l})
		}
	})
}

func (d *fakeDocker) exit(c *fakeContainer, code int) {
	d.update(func() {
		c.running = false
		d.emit(c, "die", "exitCode", strconv.Itoa(code))
	})
}

func (d *fakeDocker) remove(c *fakeContainer) {
	d.update(func() {
		d.containers = slices.DeleteFunc(d.containers, func(o *fakeContainer) bool { return o == c })
		d.emit(c, "destroy")
	})
}

// disconnect cuts all the connections and refuses new ones until up.
func (d *fakeDocker) disconnect() {
	d.update(func() { d.down = true })
	d.srv.CloseClientConnections()
}

func (d *fakeDocker) up() { d.update(func() { d.down = false }) }

func (d *fakeDocker) called(request string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, r := range d.requests {
		if r == request {
			n++
		}
	}
	return n
}

func sinceOf(r *http.Request) time.Time {
	v := r.URL.Query().Get("since")
	if v == "" {
		return time.Time{}
	}
	s, ns, _ := strings.Cut(v, ".")
	sec, _ := strconv.ParseInt(s, 10, 64)
	nsec, _ := strconv.ParseInt(ns, 10, 64)
	return time.Unix(sec, nsec)
}

func (d *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1.44")
	d.mu.Lock()
	d.requests = append(d.requests, r.Method+" "+path)
	if d.down {
		d.mu.Unlock()
		panic(http.ErrAbortHandler)
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	var c *fakeContainer
	if parts[0] == "containers" && len(parts) == 3 {
		if c = d.find(parts[1]); c == nil {
			d.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"No such container"}`)
			return
		}
	}
	var answer any
	switch {
	case path == "/_ping":
		w.Header().Set("Api-Version", "1.44")
	case path == "/info":
		answer = map[string]any{"Name": "node1"}
	case path == "/containers/json":
		list := []map[string]any{}
		for _, c := range d.containers {
			if c.running {
				list = append(list, map[string]any{"Id": c.id})
			}
		}
		answer = list
	case path == "/events":
		d.mu.Unlock()
		d.serveEvents(w, r)
		return
	case c != nil && parts[2] == "json":
		answer = map[string]any{"Id": c.id, "Name": "/" + c.name,
			"State":  map[string]any{"Running": c.running, "StartedAt": c.started},
			"Config": map[string]any{"Image": c.image, "Labels": c.labels}}
	case c != nil && parts[2] == "logs":
		status := c.logStatus
		d.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"message":"configured logging driver does not support reading"}`)
			return
		}
		d.serveLogs(w, r, c)
		return
	case c != nil && parts[2] == "restart":
		d.mu.Unlock()
		d.exit(c, 0)
		d.start(c, "booting")
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		w.WriteHeader(http.StatusForbidden)
	}
	defer d.mu.Unlock()
	if answer != nil {
		_ = json.NewEncoder(w).Encode(answer)
	}
}

func (d *fakeDocker) serveEvents(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	d.mu.Lock()
	next := len(d.events)
	if since := sinceOf(r); !since.IsZero() {
		next = 0
		for next < len(d.events) && d.events[next]["timeNano"].(int64) < since.UnixNano() {
			next++
		}
	}
	for {
		events, changed := d.events[next:], d.changed
		next = len(d.events)
		d.mu.Unlock()
		for _, e := range events {
			_ = json.NewEncoder(w).Encode(e)
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		}
		d.mu.Lock()
	}
}

func (d *fakeDocker) serveLogs(w http.ResponseWriter, r *http.Request, c *fakeContainer) {
	q := r.URL.Query()
	w.WriteHeader(http.StatusOK)
	d.mu.Lock()
	next, since := 0, sinceOf(r)
	if n, err := strconv.Atoi(q.Get("tail")); err == nil {
		next = max(0, len(c.logs)-n)
	}
	for {
		lines, running, changed := c.logs[next:], c.running, d.changed
		next = len(c.logs)
		d.mu.Unlock()
		for _, l := range lines {
			if l.at.Before(since) {
				continue
			}
			text := l.at.UTC().Format(time.RFC3339Nano) + " " + l.text + "\n"
			var b bytes.Buffer
			_ = binary.Write(&b, binary.BigEndian, []uint32{1 << 24, uint32(len(text))})
			b.WriteString(text)
			_, _ = w.Write(b.Bytes())
		}
		w.(http.Flusher).Flush()
		if q.Get("follow") != "1" && q.Get("follow") != "true" || !running {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		}
		d.mu.Lock()
	}
}

// ---- the notifications ------------------------------------------------------------

type inbox struct {
	t   *testing.T
	url string

	mu       sync.Mutex
	messages []string
}

func newInbox(t *testing.T) *inbox {
	b := &inbox{t: t}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m struct{ Title, Message string }
		_ = json.Unmarshal(body, &m)
		b.mu.Lock()
		b.messages = append(b.messages, m.Title+" | "+m.Message)
		b.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	b.url = srv.URL
	return b
}

// take waits for exactly these messages, in any order.
func (b *inbox) take(want ...string) {
	b.t.Helper()
	slices.Sort(want)
	var got []string
	for range 500 {
		b.mu.Lock()
		got = slices.Sorted(slices.Values(b.messages))
		b.mu.Unlock()
		if len(got) >= len(want) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !slices.Equal(got, want) {
		b.t.Fatalf("got\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	b.mu.Lock()
	b.messages = nil
	b.mu.Unlock()
}

// none checks that nothing arrives.
func (b *inbox) none() {
	b.t.Helper()
	time.Sleep(150 * time.Millisecond)
	b.take()
}

type fixture struct {
	*testing.T
	docker *fakeDocker
	inbox  *inbox
	m      *Monitor
	stop   func()
}

func parse(t *testing.T, inbox *inbox, yaml string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("notifications: {webhook: {url: \"" + inbox.url + "\"}}\n" + yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newFixture(t *testing.T) *fixture {
	return &fixture{T: t, docker: newDocker(t), inbox: newInbox(t)}
}

func (f *fixture) run(yaml string) {
	f.Helper()
	d := NewDispatcher(4)
	m, err := New(Host{URL: "tcp://" + strings.TrimPrefix(f.docker.srv.URL, "http://")}, Options{Certs: f.TempDir()}, parse(f.T, f.inbox, yaml), d)
	if err != nil {
		f.Fatal(err)
	}
	f.m = m
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	f.stop = sync.OnceFunc(func() {
		cancel()
		<-done
		d.Close(5 * time.Second)
	})
	f.Cleanup(f.stop)
	<-m.Attempted()
	f.settle()
}

// settle waits until every running container is being read.
func (f *fixture) settle() {
	f.Helper()
	time.Sleep(100 * time.Millisecond)
}

func (f *fixture) eventually(what string, ok func() bool) {
	f.Helper()
	for range 800 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.Fatal("timeout: " + what)
}
