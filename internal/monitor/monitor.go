package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loorisr/logalert/internal/config"
	"github.com/loorisr/logalert/internal/docker"
	"github.com/loorisr/logalert/internal/notify"
)

// Host is an entry of DOCKER_HOST.
type Host struct{ URL, Label string }

// Options are common to all hosts.
type Options struct {
	MultiHost bool
	Swarm     bool   // LOGGIFLY_MODE=swarm
	Certs     string // directory of the TLS certificates
	Debug     bool   // DEBUG_TARGET_CONFIG
}

// Monitor watches one Docker host.
type Monitor struct {
	host       Host
	opts       Options
	log        *slog.Logger
	client     *docker.Client
	dispatcher *Dispatcher
	actions    actions
	readers    sync.WaitGroup

	connected atomic.Bool
	attempted chan struct{} // closed after the first connection attempt

	identified bool // hostname, identifier and log are final

	mu         sync.Mutex
	cfg        *config.Config
	hostname   string // shown in notifications
	identifier string // prefix of titles, multi-host and swarm only
	targets    map[string]*target
	byID       map[string]*target
	lastAlive  time.Time // host clock
	lastEvent  int64     // timeNano
}

func New(host Host, opts Options, cfg *config.Config, d *Dispatcher) (*Monitor, error) {
	client, err := docker.New(host.URL, opts.Certs)
	if err != nil {
		return nil, err
	}
	m := &Monitor{
		host: host, opts: opts, client: client, cfg: cfg, dispatcher: d, log: slog.Default(),
		actions: actions{last: map[string]time.Time{}}, attempted: make(chan struct{}),
		targets: map[string]*target{}, byID: map[string]*target{},
		hostname: host.Label,
	}
	if m.hostname == "" {
		m.hostname = defaultName(host.URL)
	}
	if opts.MultiHost {
		m.identifier = m.hostname
		m.log = m.log.With("host", m.hostname)
	}
	return m, nil
}

func defaultName(host string) string {
	if u, err := url.Parse(host); err == nil && u.Scheme != "unix" && u.Hostname() != "" {
		return u.Hostname()
	}
	name, _ := os.Hostname()
	return name
}

// Connected reports whether the host is being monitored.
func (m *Monitor) Connected() bool { return m.connected.Load() }

// Attempted is closed when the first connection succeeded or failed.
func (m *Monitor) Attempted() <-chan struct{} { return m.attempted }

// Run monitors the host until ctx ends and reconnects when needed.
func (m *Monitor) Run(ctx context.Context) {
	delay := time.Second
	first := sync.OnceFunc(func() { close(m.attempted) })
	for {
		start := time.Now()
		err := m.session(ctx, first)
		m.connected.Store(false)
		first()
		if ctx.Err() != nil {
			break
		}
		if time.Since(start) > time.Minute {
			delay = time.Second
		}
		m.log.Error("not connected to Docker, retrying", "url", m.host.URL, "error", err, "retry_in", delay)
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		delay = min(2*delay, 30*time.Second)
	}
	m.readers.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.targets {
		t.flush()
	}
}

var dockerEvents = []string{"create", "start", "restart", "stop", "die", "kill", "oom", "destroy", "health_status", "rename"}

// session lasts as long as the event stream.
func (m *Monitor) session(ctx context.Context, ready func()) error {
	if err := m.client.Connect(ctx); err != nil {
		return err
	}
	m.identify(ctx)

	stream, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan docker.Event, 256)
	ended := make(chan error, 1)
	subscribed := make(chan struct{})
	// After a disconnection, catch up with the events that were missed.
	m.mu.Lock()
	since := m.lastAlive
	if m.lastEvent != 0 {
		since = time.Unix(0, m.lastEvent+1)
	}
	m.mu.Unlock()
	go func() {
		ended <- m.client.Events(stream, dockerEvents, since, func() { close(subscribed) }, func(e docker.Event) {
			select {
			case events <- e:
			case <-stream.Done():
			}
		})
	}()
	// Subscribe first, so that no start is missed between both calls.
	select {
	case <-subscribed:
	case err := <-ended:
		if docker.IsForbidden(err) {
			err = fmt.Errorf("the Docker API refuses /events, allow EVENTS in the socket proxy: %w", err)
		}
		return err
	case <-time.After(5 * time.Second): // some proxies wait for the first event
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := m.sync(ctx, false); err != nil {
		return err
	}
	m.connected.Store(true)
	m.log.Info("connected to Docker", "url", m.host.URL)
	ready()

	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-ended:
			return fmt.Errorf("event stream closed: %w", err)
		case e := <-events:
			m.handle(ctx, e)
		case <-ping.C:
			if err := m.client.Ping(ctx); err == nil {
				failures = 0
				m.mu.Lock()
				m.lastAlive = m.client.Now()
				m.mu.Unlock()
			} else if failures++; failures > 1 {
				return err
			}
		}
	}
}

// identify finds the name of the host.
func (m *Monitor) identify(ctx context.Context) {
	if m.identified || m.host.Label != "" && !m.opts.Swarm {
		return
	}
	m.identified = true
	info, err := m.client.Info(ctx)
	if err != nil {
		m.log.Warn("cannot read the name of the Docker host (blocked by a socket proxy?), "+
			"set it with DOCKER_HOST=tcp://host:2375|name", "using", m.hostname, "error", err)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.host.Label == "" && info.Name != "" {
		m.hostname = info.Name
	}
	switch {
	case m.opts.Swarm && info.Swarm.NodeID != "":
		role := "worker"
		if info.Swarm.ControlAvailable {
			role = "manager"
		}
		m.identifier = role + "@" + info.Name
	case m.opts.MultiHost:
		m.identifier = m.hostname
	}
	if m.identifier != "" {
		m.log = slog.Default().With("host", m.identifier)
	}
}

// Title prefixes a title with the name of the host when there are several.
func (m *Monitor) Title(title string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.identifier == "" {
		return title
	}
	return "[" + m.identifier + "] - " + title
}

// Reload applies a new configuration to the running containers.
func (m *Monitor) Reload(ctx context.Context, cfg *config.Config) {
	m.mu.Lock()
	m.cfg = cfg
	for _, t := range m.targets {
		d := cfg.Resolve(t.snap.Container, m.hostname)
		if d.Target == nil && t.configured() {
			t.log.Info("no longer monitored", "reason", d.Reason)
		}
		t.configure(cfg, t.snap, d.Target)
		if d.Target == nil || len(d.Target.Keywords) == 0 {
			t.mu.Lock()
			for _, s := range t.sources {
				s.stop()
			}
			t.mu.Unlock()
		}
	}
	m.mu.Unlock()
	if m.Connected() {
		if err := m.sync(ctx, true); err != nil {
			slog.Error("cannot list the containers", "url", m.host.URL, "error", err)
		}
	}
}

// sync starts monitoring the containers that are running.
func (m *Monitor) sync(ctx context.Context, reload bool) error {
	now := m.client.Now()
	ids, err := m.client.Running(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, t := range m.byID {
		if slices.Contains(ids, id) {
			continue
		}
		t.mu.Lock()
		t.sources[id].running = false
		t.mu.Unlock()
		// Removed while we were disconnected.
		if _, err := m.client.Inspect(ctx, id); docker.IsNotFound(err) {
			m.detach(t, id)
		}
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.attach(ctx, id, func(c docker.Container) bool {
			// After a disconnection, read new containers from their start.
			return !reload && !m.lastAlive.IsZero() && c.State.StartedAt.After(m.lastAlive)
		})
	}
	m.lastAlive = now
	return nil
}

// attach monitors a running container if it is configured. fromStart tells
// whether to read all its logs or only the new lines.
func (m *Monitor) attach(ctx context.Context, id string, fromStart func(docker.Container) bool) *target {
	c, err := m.client.Inspect(ctx, id)
	if err != nil {
		if !docker.IsNotFound(err) {
			m.log.Error("cannot inspect the container", "id", id[:min(12, len(id))], "error", err)
		}
		return nil
	}
	s := newSnapshot(c.ID, c.Name, c.Config.Image, c.Config.Labels)
	s.tty = c.Config.Tty
	t := m.register(ctx, s)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	src, all := t.sources[s.ID], fromStart(c)
	if !c.State.Running && !all {
		return t
	}
	if !src.running && !src.reading {
		t.log.Info("monitoring", "image", s.Image)
	}
	// A container that already exited still has logs to read.
	t.follow(ctx, src, c.State.StartedAt, !all)
	return t
}

// register evaluates the configuration for a container. It returns nil when
// the container is not configured.
func (m *Monitor) register(ctx context.Context, s snapshot) *target {
	if s.IsSwarm() {
		if labels, err := m.client.ServiceLabels(ctx, s.Labels[labelServiceID]); err == nil {
			s.ServiceLabels = labels
		}
	}
	d := m.cfg.Resolve(s.Container, m.hostname)
	t := m.targets[s.key()]
	src := &source{id: s.ID}
	if old := m.byID[s.ID]; old != nil && old != t {
		// The container was renamed.
		old.mu.Lock()
		src.last = old.sources[s.ID].last
		old.sources[s.ID].stop()
		old.mu.Unlock()
		m.detach(old, s.ID)
	}
	if d.Target == nil {
		m.log.Debug("not monitored", "container", s.name, "reason", d.Reason)
		if t == nil {
			return nil
		}
	} else if isSelf(s.ID) {
		m.log.Warn("LogAlert does not monitor itself", "container", s.name)
		return nil
	}
	if t == nil {
		t = newTarget(m, s)
		m.targets[s.key()] = t
	}
	if m.opts.Debug && d.Target != nil {
		m.log.Info("effective configuration", "container", s.name, "rules", d.Reason, "config", d.Target.String())
	}
	t.configure(m.cfg, s, d.Target)
	t.mu.Lock()
	t.gone = time.Time{}
	if t.sources[s.ID] == nil {
		t.sources[s.ID] = src
	}
	t.mu.Unlock()
	m.byID[s.ID] = t
	if d.Target == nil {
		return nil
	}
	return t
}

func (m *Monitor) handle(ctx context.Context, e docker.Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := e.Actor.ID
	if e.TimeNano != 0 {
		if e.TimeNano < m.lastEvent {
			return
		}
		m.lastEvent = e.TimeNano
	}
	m.lastAlive = m.client.Now()

	switch e.Action {
	case "rename":
		m.attach(ctx, id, func(docker.Container) bool { return false })
		return
	case "start":
		if t := m.attach(ctx, id, func(docker.Container) bool { return true }); t != nil && m.cfg.App.System.MonitorEvent {
			title := notify.AppName
			if m.identifier != "" {
				title = "[" + m.identifier + "] - " + title
			}
			m.dispatcher.Notify(m.log, m.cfg, title, "Monitoring new container: "+t.snap.name)
		}
	}
	t := m.byID[id]
	if t == nil {
		// Never seen running: the event itself describes the container.
		a := e.Actor.Attributes
		m.register(ctx, newSnapshot(id, a["name"], a["image"], a))
		if t = m.byID[id]; t == nil {
			return
		}
	}
	t.event(e)
	switch e.Action {
	case "die":
		// The reader stops by itself after the last lines.
		t.mu.Lock()
		t.sources[id].running = false
		t.mu.Unlock()
	case "destroy":
		m.detach(t, id)
	}
}

// detach removes a container from its target.
func (m *Monitor) detach(t *target, id string) {
	delete(m.byID, id)
	t.mu.Lock()
	delete(t.sources, id)
	if len(t.sources) == 0 {
		t.gone = time.Now()
	}
	t.mu.Unlock()
	m.forget()
}

// forget drops the targets whose container was removed long ago.
func (m *Monitor) forget() {
	for key, t := range m.targets {
		if !t.gone.IsZero() && time.Since(t.gone) > 24*time.Hour {
			delete(m.targets, key)
		}
	}
}

// Summary lists the monitored containers.
func (m *Monitor) Summary() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var containers, tasks []string
	for _, t := range m.targets {
		if !t.active() {
			continue
		}
		if t.snap.IsSwarm() {
			tasks = append(tasks, t.snap.name)
		} else {
			containers = append(containers, t.snap.name)
		}
	}
	var blocks []string
	add := func(title string, names []string) {
		if len(names) == 0 {
			return
		}
		slices.Sort(names)
		title = fmt.Sprintf("✅ %s (%d)", title, len(names))
		if m.cfg.App.CompactSummary {
			blocks = append(blocks, title+": "+strings.Join(names, ", "))
		} else {
			blocks = append(blocks, title+":\n - "+strings.Join(names, "\n - "))
		}
	}
	add("Monitored containers", containers)
	add("Monitored Swarm tasks / containers", tasks)
	text := strings.Join(blocks, "\n\n")
	switch {
	case !m.Connected():
		text = "❌ Cannot connect to Docker (" + m.host.URL + ")"
	case text == "":
		text = "❌ No containers or Swarm services are configured."
	}
	if m.identifier != "" {
		text = "[" + m.identifier + "]\n\n" + text
	}
	return text
}

// ParseHosts reads DOCKER_HOST: comma separated URLs with optional "|label".
// The local socket is added when it exists.
func ParseHosts(value, socket string) ([]Host, error) {
	var hosts []Host
	for _, item := range strings.Split(value, ",") {
		u, label, _ := strings.Cut(item, "|")
		if u = strings.TrimSpace(u); u != "" {
			hosts = append(hosts, Host{u, strings.TrimSpace(label)})
		}
	}
	local := "unix://" + socket
	if _, err := os.Stat(socket); err == nil && !slices.ContainsFunc(hosts, func(h Host) bool { return h.URL == local }) {
		hosts = append(hosts, Host{URL: local})
	}
	if len(hosts) == 0 {
		return nil, errors.New("no Docker host: mount /var/run/docker.sock or set DOCKER_HOST")
	}
	return hosts, nil
}
