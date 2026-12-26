// Package monitor follows the containers of a Docker host and runs the
// configured triggers.
package monitor

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/loorisr/logalert/internal/config"
	"github.com/loorisr/logalert/internal/docker"
	"github.com/loorisr/logalert/internal/notify"
	"github.com/loorisr/logalert/internal/render"
)

const maxPending = 1000

// Dispatcher runs triggers in a few workers, so that a slow notification
// service never blocks the reading of logs.
type Dispatcher struct {
	Sender *notify.Sender

	ctx    context.Context
	cancel context.CancelFunc
	jobs   chan func(context.Context)
	wg     sync.WaitGroup

	mu     sync.RWMutex
	closed bool
}

func NewDispatcher(workers int) *Dispatcher {
	ctx, cancel := context.WithCancel(context.Background())
	d := &Dispatcher{
		Sender: notify.NewSender(), ctx: ctx, cancel: cancel,
		jobs: make(chan func(context.Context), maxPending),
	}
	for range workers {
		d.wg.Go(func() {
			for job := range d.jobs {
				job(ctx)
			}
		})
	}
	return d
}

func (d *Dispatcher) submit(log *slog.Logger, job func(context.Context)) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	select {
	case d.jobs <- job:
	default:
		log.Error("too many pending notifications, dropping one", "limit", maxPending)
	}
}

// Close lets the pending triggers finish, for at most the given time.
func (d *Dispatcher) Close(limit time.Duration) {
	d.mu.Lock()
	d.closed = true
	close(d.jobs)
	d.mu.Unlock()
	stop := time.AfterFunc(limit, d.cancel)
	d.wg.Wait()
	stop.Stop()
	d.cancel()
}

// Notify sends a message that does not come from a container.
func (d *Dispatcher) Notify(log *slog.Logger, cfg *config.Config, title, message string) {
	d.submit(log, func(ctx context.Context) {
		_ = d.Sender.Send(ctx, log, cfg.ForDelivery(config.Settings{}),
			notify.Message{Title: title, Body: render.Clean(message, cfg.App.MaxMessageLength)})
	})
}

// trigger is everything that happens after a match.
type trigger struct {
	log      *slog.Logger
	cfg      *config.Config
	settings config.Settings
	rule     config.Trigger
	context  *render.Context
	client   *docker.Client
	tty      bool
	action   func(ctx context.Context, action, self string, cooldown int) *render.Action
}

// Compose builds the message sent for a match.
func Compose(cfg *config.Config, s config.Settings, c *render.Context) notify.Message {
	template := config.Val(s.MessageTemplate)
	return notify.Message{
		Title:      c.Title(config.Val(s.TitleTemplate)),
		Body:       render.Clean(c.Message(template), cfg.App.MaxMessageLength),
		HTML:       render.IsHTML(template),
		Info:       c.Info(),
		JSONFields: c.JSONFields(), RegexFields: c.Groups,
	}
}

func (d *Dispatcher) run(t trigger) {
	d.submit(t.log, func(ctx context.Context) {
		s := t.settings
		// Before the action, which writes other lines or removes the container.
		var attachment *notify.Attachment
		if config.Val(s.AttachLogfile) {
			attachment = t.logfile(ctx)
		}
		if t.rule.ContainerAction != "" {
			t.context.Action = t.action(ctx, t.rule.ContainerAction, t.context.ContainerName, config.Val(s.ContainerActionCooldown))
		}
		delivery := t.cfg.ForDelivery(s)
		silent := config.Val(s.DisableTriggerNotifications)
		msg := Compose(t.cfg, s, t.context)
		msg.Attachment = attachment
		if !silent {
			_ = d.Sender.Send(ctx, t.log, delivery, msg) // errors are logged
		}
		for _, a := range t.rule.OliveTinActions {
			if config.Val(s.OliveTinURL) == "" {
				t.log.Error("cannot run the OliveTin action, olivetin_url is not set", "action", a.ID)
				continue
			}
			title, body, err := d.Sender.RunOliveTin(ctx, s, a)
			if err != nil {
				t.log.Error("OliveTin action failed", "action", a.ID, "error", err)
			} else {
				t.log.Info(title)
			}
			if !silent {
				result := msg
				result.Title, result.Body, result.HTML = title, render.Clean(body, t.cfg.App.MaxMessageLength), false
				_ = d.Sender.Send(ctx, t.log, delivery, result)
			}
		}
	})
}

func (t trigger) logfile(ctx context.Context) *notify.Attachment {
	lines := config.Val(t.settings.AttachmentLines)
	if lines <= 0 {
		return nil
	}
	text, err := t.client.Tail(ctx, t.context.ContainerID, lines, t.tty)
	if err != nil || text == "" {
		t.log.Error("cannot attach the logs", "error", err)
		return nil
	}
	return &notify.Attachment{Name: logfileName(lines, t.context.Target), Content: text}
}
