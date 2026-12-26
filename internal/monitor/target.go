package monitor

import (
	"context"
	"encoding/json"
	"log/slog"
	"math/rand/v2"
	"regexp"
	"sync"
	"time"

	"github.com/loorisr/logalert/internal/config"
	"github.com/loorisr/logalert/internal/docker"
	"github.com/loorisr/logalert/internal/logproc"
	"github.com/loorisr/logalert/internal/render"
)

const (
	labelServiceID   = "com.docker.swarm.service.id"
	labelServiceName = "com.docker.swarm.service.name"
	labelTaskID      = "com.docker.swarm.task.id"
	labelTaskName    = "com.docker.swarm.task.name"
	labelStack       = "com.docker.stack.namespace"
)

// snapshot is what we know about a container.
type snapshot struct {
	config.Container
	name string // container name, or service.replica
	tty  bool
}

func newSnapshot(id, name, image string, labels map[string]string) snapshot {
	s := snapshot{Container: config.Container{ID: id, Name: name, Image: image, Labels: labels}, name: name}
	if labels[labelServiceID] == "" {
		return s
	}
	s.Service, s.Stack = labels[labelServiceName], labels[labelStack]
	if s.Service != "" {
		s.name = s.Service
		replica := regexp.MustCompile(regexp.QuoteMeta(s.Service) + `\.(\d+)\.` + regexp.QuoteMeta(labels[labelTaskID]) + `$`)
		if m := replica.FindStringSubmatch(labels[labelTaskName]); m != nil {
			s.name += "." + m[1]
		}
	}
	return s
}

func (s snapshot) key() string {
	if s.IsSwarm() {
		return "swarm/" + s.name
	}
	return "container/" + s.name
}

// source is one container feeding a target.
type source struct {
	id      string
	running bool

	reading bool               // a goroutine follows the logs
	cancel  context.CancelFunc // stops it
	wake    chan struct{}      // makes it retry at once
	starts  int                // number of (re)starts of the container
	last    time.Time          // time of the last line read
}

// target is a container, identified by its name: its state (cooldowns, log
// format...) survives restarts and updates of the image.
type target struct {
	m   *Monitor
	log *slog.Logger

	proc    *logproc.Processor
	tracker *logproc.Tracker

	mu      sync.Mutex
	snap    snapshot
	cfg     *config.Target // nil: not configured
	root    *config.Config
	sources map[string]*source
	gone    time.Time               // when the last container was removed
	buffers map[string]*eventBuffer // events waiting for `buffer.seconds`
}

type eventBuffer struct {
	count int
	timer *time.Timer
	flush func(count int)
}

func newTarget(m *Monitor, s snapshot) *target {
	t := &target{
		m: m, log: m.log.With("container", s.name), snap: s, tracker: logproc.NewTracker(),
		sources: map[string]*source{}, buffers: map[string]*eventBuffer{},
	}
	t.proc = logproc.New(t.log, t.matched)
	return t
}

func (t *target) configure(root *config.Config, s snapshot, cfg *config.Target) {
	t.mu.Lock()
	t.snap, t.cfg, t.root = s, cfg, root
	t.mu.Unlock()
	if cfg != nil {
		t.proc.Configure(cfg, root.App.MultiLineEntries)
	}
}

func (t *target) configured() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cfg != nil
}

// active reports whether the target is monitored right now.
func (t *target) active() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cfg == nil {
		return false
	}
	for _, s := range t.sources {
		if s.running {
			return true
		}
	}
	return false
}

func (t *target) context() *render.Context {
	s := t.snap
	return &render.Context{
		Target: s.name, HostIdentifier: t.m.identifier, Hostname: t.m.hostname, Swarm: s.IsSwarm(),
		ContainerID: s.ID, ContainerName: s.Name, Image: s.Image, Service: s.Service, Stack: s.Stack,
		Time: time.Now(),
	}
}

func (t *target) fire(rule config.Trigger, settings config.Settings, c *render.Context) {
	if on := rule.TriggerOn; on != nil {
		c.TriggerCount, c.TriggerTimeframe = &on.Count, &on.Timeframe
	}
	t.m.dispatcher.run(trigger{
		log: t.log, cfg: t.root, settings: settings, rule: rule, context: c,
		client: t.m.client, tty: t.snap.tty, action: t.m.perform,
	})
}

// matched is called by the log processor.
func (t *target) matched(match logproc.Match) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cfg == nil {
		return
	}
	c := t.context()
	c.Entry, c.Keywords, c.Groups = match.Entry, match.Keywords, match.Groups
	c.BufferedLines = new(1)
	if b := match.Buffer; b != nil {
		c.BufferMatches, c.BufferSeconds, c.BufferedLines = &b.Matches, &b.Seconds, &b.Lines
	}
	t.log.Info("keyword found", "keywords", match.Keywords)
	t.fire(match.Trigger, match.Settings, c)
}

// ---- events -----------------------------------------------------------------

// eventNames lists the `container_events` a Docker event stands for, the most
// specific first.
func eventNames(e docker.Event) []string {
	switch e.Action {
	case "die":
		if e.Actor.Attributes["exitCode"] != "0" {
			return []string{"crash", "die"}
		}
	case "health_status: healthy", "health_status: unhealthy", "health_status: starting":
		return []string{e.Action[len("health_status: "):]}
	}
	return []string{e.Action}
}

func (t *target) event(e docker.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cfg == nil {
		return
	}
	for _, name := range eventNames(e) {
		// The last one is the most specific: rules come after defaults.
		for i := len(t.cfg.Events) - 1; i >= 0; i-- {
			if rule := t.cfg.Events[i]; rule.Event == name {
				t.eventMatched(e, rule)
				return
			}
		}
	}
}

func (t *target) eventMatched(e docker.Event, rule config.Trigger) {
	settings := config.Merge(rule.Settings, t.cfg.Settings)
	key := ""
	if b := settings.Buffer; b != nil && b.Seconds > 0 {
		config, _ := json.Marshal(b)
		key = rule.Key() + string(config)
		if b := t.buffers[key]; b != nil {
			b.count++
			return
		}
	}
	if !t.tracker.Allow(rule.Event, config.Val(settings.TriggerCooldown), rule.TriggerOn) {
		t.log.Debug("event on cooldown or below trigger_on", "event", rule.Event)
		return
	}
	t.log.Info("container event", "event", rule.Event)

	c := t.context()
	c.Event = rule.Event
	c.Time = time.Unix(0, e.TimeNano)
	if e.TimeNano == 0 {
		c.Time = time.Unix(e.Time, 0)
	}
	if v, ok := e.Actor.Attributes["exitCode"]; ok {
		c.ExitCode = &v
	}
	if v, ok := e.Actor.Attributes["signal"]; ok {
		c.Signal = &v
	}
	if key == "" {
		t.tracker.Fired(rule.Event)
		c.BufferMatches = new(1)
		t.fire(rule, settings, c)
		return
	}
	b := &eventBuffer{count: 1, flush: func(count int) {
		t.tracker.Fired(rule.Event)
		c.BufferMatches, c.BufferSeconds = &count, &settings.Buffer.Seconds
		t.fire(rule, settings, c)
	}}
	b.timer = time.AfterFunc(time.Duration(settings.Buffer.Seconds)*time.Second, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.buffers[key] == b {
			delete(t.buffers, key)
			b.flush(b.count)
		}
	})
	t.buffers[key] = b
}

// flush fires everything that is still waiting, before the shutdown.
func (t *target) flush() {
	t.proc.Flush()
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, b := range t.buffers {
		delete(t.buffers, key)
		b.timer.Stop()
		b.flush(b.count)
	}
}

// ---- logs ---------------------------------------------------------------------

// follow starts reading the logs of a source, unless it is already done.
// onlyNew skips the lines written before now.
func (t *target) follow(ctx context.Context, s *source, started time.Time, onlyNew bool) {
	s.running = true
	s.starts++
	if s.reading {
		select {
		case s.wake <- struct{}{}:
		default:
		}
		return
	}
	if len(t.cfg.Keywords) == 0 {
		return // only events are of interest
	}
	o := docker.LogOptions{Follow: true, TTY: t.snap.tty}
	switch {
	case !s.last.IsZero():
		o.Since = s.last.Add(1)
	case onlyNew:
		o.OnlyNew = true
	default:
		o.Since = started.Add(-time.Second)
	}
	ctx, s.cancel = context.WithCancel(ctx)
	s.reading, s.wake = true, make(chan struct{}, 1)
	t.m.readers.Go(func() { t.read(ctx, s, o) })
}

// stop ends the reading of the logs. The next lines are of no interest.
func (s *source) stop() {
	if s.reading {
		s.cancel()
		s.reading = false
	}
	s.last = time.Time{}
}

func (t *target) read(ctx context.Context, s *source, o docker.LogOptions) {
	client := t.m.client
	begin := client.Now()
	if o.OnlyNew {
		if tail, err := client.Tail(ctx, s.id, 100, o.TTY); err == nil {
			t.proc.Learn(tail)
		}
	}
	for delay := time.Second; ; {
		t.mu.Lock()
		starts := s.starts
		t.mu.Unlock()

		opened := time.Now()
		err := client.Logs(ctx, s.id, o, func(ts time.Time, line string) {
			t.mu.Lock()
			if ctx.Err() == nil && ts.After(s.last) {
				s.last = ts
			}
			t.mu.Unlock()
			t.proc.Line(line)
		})
		if ctx.Err() != nil {
			return
		}
		if time.Since(opened) > time.Minute {
			delay = time.Second
		}

		if docker.IsUnsupported(err) {
			t.log.Error("cannot read the logs of this container", "error", err)
			t.mu.Lock()
			if ctx.Err() == nil {
				s.reading = false
				s.cancel()
			}
			t.mu.Unlock()
			return
		}

		// The stream ends when the container stops or the connection breaks.
		c, inspectErr := client.Inspect(ctx, s.id)
		stopped := docker.IsNotFound(inspectErr) || inspectErr == nil && (!c.State.Running || c.State.Status == "restarting")
		t.mu.Lock()
		if ctx.Err() != nil {
			t.mu.Unlock()
			return
		}
		restarted := s.starts != starts
		if stopped && !restarted {
			s.reading = false
			s.cancel()
			t.mu.Unlock()
			t.log.Debug("logs closed", "id", s.id[:min(12, len(s.id))])
			return
		}
		o.OnlyNew, o.Since = false, begin
		if !s.last.IsZero() {
			o.Since = s.last.Add(1)
		}
		t.mu.Unlock()
		if restarted {
			continue
		}

		if err != nil {
			t.log.Warn("log stream interrupted", "error", err, "retry_in", delay)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(delay + rand.N(delay/4)):
		}
		delay = min(2*delay, 30*time.Second)
	}
}
