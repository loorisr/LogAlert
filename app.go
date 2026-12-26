package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/loorisr/logalert/internal/config"
	"github.com/loorisr/logalert/internal/monitor"
	"github.com/loorisr/logalert/internal/notify"
	"github.com/loorisr/logalert/internal/render"
)

type app struct {
	path       string
	content    []byte // of the configuration file in use
	dispatcher *monitor.Dispatcher
	monitors   []*monitor.Monitor
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup

	mu  sync.Mutex
	cfg *config.Config
}

// loadConfig reads and checks the configuration.
func loadConfig(path string) (*config.Config, error) {
	cfg, found, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	if !found {
		slog.Warn("configuration file not found, using environment variables only", "path", path)
	}
	var problems []string
	channel := false
	for _, l := range cfg.Levels() {
		if err := notify.Check(l.Settings); err != nil {
			problems = append(problems, l.Path+": "+strings.ReplaceAll(err.Error(), "\n", "; "))
		}
		for _, t := range []*string{l.TitleTemplate, l.MessageTemplate} {
			if err := render.CheckTemplate(config.Val(t)); err != nil {
				slog.Warn("invalid template, the default text will be used", "in", l.Path, "error", err)
			}
		}
		channel = channel || config.Val(l.AppriseURL) != "" || config.Val(l.WebhookURL) != "" || config.Val(l.NtfyTopic) != ""
	}
	if len(problems) > 0 {
		if config.Strict() {
			return nil, errors.New("invalid configuration:\n  - " + strings.Join(problems, "\n  - "))
		}
		for _, p := range problems {
			slog.Warn("ignoring error in config: " + p)
		}
	}
	if !channel {
		slog.Warn("no notification service is configured")
	}
	return cfg, nil
}

func newApp() (*app, error) {
	a := &app{path: config.Path()}
	a.content, _ = os.ReadFile(a.path)
	cfg, err := loadConfig(a.path)
	if err != nil {
		return nil, err
	}
	a.use(cfg)

	hosts, err := monitor.ParseHosts(os.Getenv("DOCKER_HOST"), "/var/run/docker.sock")
	if err != nil {
		return nil, err
	}
	a.dispatcher = monitor.NewDispatcher(config.EnvInt("MAX_TRIGGER_WORKERS", 8, 1))
	a.ctx, a.cancel = context.WithCancel(context.Background())
	opts := monitor.Options{
		MultiHost: len(hosts) > 1,
		Swarm:     strings.EqualFold(strings.TrimSpace(config.EnvOr("LOGGIFLY_MODE", "")), "swarm"),
		Certs:     "/certs",
		Debug:     config.EnvBool("DEBUG_TARGET_CONFIG"),
	}
	for _, h := range hosts {
		m, err := monitor.New(h, opts, cfg, a.dispatcher)
		if err != nil {
			return nil, fmt.Errorf("DOCKER_HOST %s: %w", h.URL, err)
		}
		a.monitors = append(a.monitors, m)
	}
	return a, nil
}

func (a *app) use(cfg *config.Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg = cfg
	if cfg.App.LogLevel != "" {
		logLevel.Set(parseLevel(cfg.App.LogLevel))
	}
}

func (a *app) current() *config.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

// start returns once every host was contacted, or when stopping is closed.
func (a *app) start(stopping <-chan struct{}) {
	for _, m := range a.monitors {
		a.wg.Go(func() { m.Run(a.ctx) })
	}
	timeout := time.After(20 * time.Second)
	for _, m := range a.monitors {
		select {
		case <-m.Attempted():
		case <-timeout:
		case <-stopping:
			return
		}
	}
	summary := a.summary()
	slog.Info("LogAlert started", "text", summary)
	if cfg := a.current(); cfg.App.System.Start {
		a.dispatcher.Notify(slog.Default(), cfg, a.title("LogAlert started"), summary)
	}
	a.wg.Go(a.heartbeat)
	a.wg.Go(a.watchConfig)
}

// title adds the name of the swarm node, if any.
func (a *app) title(s string) string {
	if len(a.monitors) == 1 {
		return a.monitors[0].Title(s)
	}
	return s
}

func (a *app) summary() string {
	parts := make([]string, len(a.monitors))
	for i, m := range a.monitors {
		parts[i] = m.Summary()
	}
	return strings.Join(parts, "\n\n"+strings.Repeat("-", 60)+"\n\n")
}

// stop fits in the 10 seconds given by `docker stop`.
func (a *app) stop() {
	slog.Info("shutting down")
	if cfg := a.current(); cfg.App.System.Shutdown {
		a.dispatcher.Notify(slog.Default(), cfg, a.title("LogAlert"), "Shutting down")
	}
	a.cancel()
	a.wg.Wait() // flushes the buffered entries
	a.dispatcher.Close(8 * time.Second)
	_ = os.Remove(heartbeatPath())
	slog.Info("stopped")
}

// watchConfig polls the file: it is simpler than inotify and also works with
// network shares and with editors that replace the file.
func (a *app) watchConfig() {
	failed := []byte(nil)
	previous := a.content
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		if !a.current().App.ReloadConfig {
			continue
		}
		data, err := os.ReadFile(a.path)
		stable := bytes.Equal(data, previous) // not being written any more
		previous = data
		if err != nil || !stable || bytes.Equal(data, a.content) || failed != nil && bytes.Equal(data, failed) {
			continue
		}
		slog.Info("the configuration file has changed, reloading it")
		cfg, err := loadConfig(a.path)
		if err != nil {
			failed = data
			slog.Error("keeping the previous configuration", "text", err)
			if cfg := a.current(); cfg.App.System.ConfigReload {
				a.dispatcher.Notify(slog.Default(), cfg, a.title("LogAlert: the new configuration is invalid"),
					"The previous configuration is still in use.\n\n"+err.Error())
			}
			continue
		}
		a.content, failed = data, nil
		a.use(cfg)
		for _, m := range a.monitors {
			m.Reload(a.ctx, cfg)
		}
		summary := a.summary()
		slog.Info("configuration reloaded", "text", summary)
		if cfg.App.System.ConfigReload {
			a.dispatcher.Notify(slog.Default(), cfg, a.title("LogAlert: The config file was reloaded"), summary)
		}
	}
}

func heartbeatPath() string { return config.EnvOr("HEARTBEAT_PATH", "/dev/shm/loggifly-heartbeat") }

func heartbeatInterval() time.Duration {
	return time.Duration(config.EnvInt("HEARTBEAT_INTERVAL", 60, 3)) * time.Second
}

func healthcheckEnabled() bool {
	v, ok := config.Env("ENABLE_HEALTHCHECK")
	return !ok || !strings.EqualFold(strings.TrimSpace(v), "false")
}

// heartbeat proves to the healthcheck that at least one host is monitored.
func (a *app) heartbeat() {
	if !healthcheckEnabled() {
		return
	}
	path := heartbeatPath()
	for {
		alive := false
		for _, m := range a.monitors {
			alive = alive || m.Connected()
		}
		if !alive {
			_ = os.Remove(path)
		} else if err := os.WriteFile(path, fmt.Append(nil, time.Now().Unix()), 0o644); err != nil {
			slog.Debug("cannot write the heartbeat file", "error", err)
		}
		// Check often after a loss, so that the recovery is seen quickly.
		wait := heartbeatInterval()
		if !alive {
			wait = min(wait, 5*time.Second)
		}
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func healthcheck() int {
	if !healthcheckEnabled() {
		return 0
	}
	info, err := os.Stat(heartbeatPath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "no Docker host is monitored:", err)
		return 1
	}
	if age := time.Since(info.ModTime()); age > heartbeatInterval()*3/2 {
		fmt.Fprintf(os.Stderr, "the last heartbeat is too old: %v\n", age.Round(time.Second))
		return 1
	}
	return 0
}
