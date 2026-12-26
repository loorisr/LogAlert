// Package notify delivers notifications through ntfy, Pushover, email and
// webhooks, and runs OliveTin actions.
package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/loorisr/logalert/internal/config"
)

// AppName is used as the default sender name.
const AppName = "LogAlert"

// Message is a rendered notification.
type Message struct {
	Title, Body string
	HTML        bool // the message template contains HTML
	Attachment  *Attachment

	// Webhook only; nil for system notifications.
	Info                    map[string]any
	JSONFields, RegexFields map[string]any
}

type Attachment struct {
	Name    string
	Content string
}

// job is one delivery that can be retried on its own.
type job func(ctx context.Context) error

// channel is a configured destination. Its jobs run in order.
type channel struct {
	name string
	jobs []job
}

// permanent marks errors for which a retry is useless.
type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// Sender delivers messages.
type Sender struct {
	client      *http.Client
	retryDelays []time.Duration
	pushoverURL string
}

func NewSender() *Sender {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.IdleConnTimeout = 15 * time.Second
	return &Sender{
		client:      &http.Client{Transport: transport},
		retryDelays: []time.Duration{5 * time.Second, 20 * time.Second},
		pushoverURL: "https://api.pushover.net/1/messages.json",
	}
}

// Check validates the notification settings of one level without sending.
func Check(s config.Settings) error {
	if raw := config.Val(s.AppriseURL); raw != "" {
		targets, err := parseApprise(raw)
		if err != nil {
			return err
		}
		for _, t := range targets {
			if e, ok := t.(*email); ok {
				e.warn()
			}
		}
	}
	for _, raw := range []*string{s.NtfyURL, s.WebhookURL, s.OliveTinURL} {
		if v := config.Val(raw); v != "" {
			if u, err := url.Parse(v); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
				return errors.New("ntfy, webhook and OliveTin URLs must start with http:// or https://")
			}
		}
	}
	return nil
}

// Channels names the services that would receive a message.
func Channels(s config.Settings) []string {
	var out []string
	if config.Val(s.NtfyURL) != "" && config.Val(s.NtfyTopic) != "" {
		out = append(out, "ntfy")
	}
	targets, _ := parseApprise(config.Val(s.AppriseURL))
	for _, t := range targets {
		switch t := t.(type) {
		case *pushover:
			out = append(out, "Pushover")
		case *email:
			out = append(out, "email to "+addressList(t.to))
		}
	}
	if config.Val(s.WebhookURL) != "" {
		out = append(out, "webhook")
	}
	if out == nil {
		return []string{"no notification service"}
	}
	return out
}

// Send delivers the message to every channel of s and waits for the result.
// It returns an error when at least one delivery failed.
func (s *Sender) Send(ctx context.Context, log *slog.Logger, set config.Settings, msg Message) error {
	var channels []channel
	var errs []error
	if config.Val(set.NtfyURL) != "" && config.Val(set.NtfyTopic) != "" {
		channels = append(channels, s.ntfy(set, msg))
	}
	if raw := config.Val(set.AppriseURL); raw != "" {
		targets, err := parseApprise(raw)
		if err != nil {
			log.Error("invalid apprise_url", "error", err)
			errs = append(errs, err)
		}
		for _, t := range targets {
			channels = append(channels, t.channel(s, msg))
		}
	}
	if config.Val(set.WebhookURL) != "" {
		channels = append(channels, s.webhook(set, msg))
	}
	if len(channels) == 0 && len(errs) == 0 {
		log.Debug("no notification channel is configured", "title", msg.Title)
		return nil
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range channels {
		wg.Go(func() {
			for _, j := range c.jobs {
				if err := s.retry(ctx, log, c.name, j); err != nil {
					log.Error("notification failed", "channel", c.name, "error", err)
					mu.Lock()
					errs = append(errs, fmt.Errorf("%s: %w", c.name, err))
					mu.Unlock()
					continue
				}
				log.Info("notification sent", "channel", c.name, "title", msg.Title)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (s *Sender) retry(ctx context.Context, log *slog.Logger, name string, j job) error {
	for i := 0; ; i++ {
		err := j(ctx)
		if err == nil || i == len(s.retryDelays) || errors.As(err, new(permanent)) || ctx.Err() != nil {
			return err
		}
		log.Warn("notification failed, retrying", "channel", name, "delay", s.retryDelays[i], "error", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(s.retryDelays[i]):
		}
	}
}

// post sends a request and checks the status. Errors never contain the URL,
// which may hold credentials.
func (s *Sender) post(ctx context.Context, target, body string, header http.Header, timeout time.Duration) error {
	_, _, err := s.request(ctx, http.MethodPost, target, body, header, timeout)
	return err
}

func (s *Sender) request(ctx context.Context, method, target, body string, header http.Header, timeout time.Duration) (string, http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	if err != nil {
		return "", nil, permanent{errors.New("invalid URL")}
	}
	for k, v := range header {
		if len(v) > 0 && http.CanonicalHeaderKey(k) == "Host" {
			req.Host = v[0]
		} else {
			req.Header[k] = v
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", AppName)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return "", nil, fmt.Errorf("cannot reach %s: %w", req.URL.Hostname(), err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 == 2 {
		return string(data), resp.Header, nil
	}
	answer := strings.TrimSpace(string(data))
	if r := []rune(answer); len(r) > 300 {
		answer = string(r[:300]) + "…"
	}
	err = fmt.Errorf("%s answered %s: %s", req.URL.Hostname(), resp.Status, answer)
	if resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusRequestTimeout {
		err = permanent{err}
	}
	return "", nil, err
}
