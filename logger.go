package main

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// logHandler prints compact lines:
//
//	2026-01-02 15:04:05 INFO  monitoring container=web image=nginx
type logHandler struct {
	mu     *sync.Mutex
	out    io.Writer
	level  *slog.LevelVar
	prefix string // attributes given to With
}

func (h *logHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }

func (h *logHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Time.Format(time.DateTime))
	b.WriteByte(' ')
	level := r.Level.String()
	b.WriteString(level + strings.Repeat(" ", max(1, 6-len(level))))
	b.WriteString(r.Message)
	b.WriteString(h.prefix)
	r.Attrs(func(a slog.Attr) bool {
		writeAttr(&b, a)
		return true
	})
	b.WriteByte('\n')
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.out, b.String())
	return err
}

func (h *logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var b strings.Builder
	b.WriteString(h.prefix)
	for _, a := range attrs {
		writeAttr(&b, a)
	}
	c := *h
	c.prefix = b.String()
	return &c
}

func (h *logHandler) WithGroup(string) slog.Handler { return h }

func writeAttr(b *strings.Builder, a slog.Attr) {
	v := a.Value.Resolve().String()
	if v == "" || v == "<nil>" {
		return
	}
	// Blocks of text stay readable, anything else is quoted when ambiguous.
	if a.Key == "text" {
		b.WriteString("\n" + strings.TrimRight(v, "\n"))
		return
	}
	if strings.ContainsAny(v, " \"=\n\r\t") {
		v = strconv.Quote(v)
	}
	b.WriteString(" " + a.Key + "=" + v)
}

// parseLevel accepts the names used by LoggiFly.
func parseLevel(name string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "DEBUG":
		return slog.LevelDebug
	case "WARNING", "WARN":
		return slog.LevelWarn
	case "ERROR", "CRITICAL":
		return slog.LevelError
	}
	return slog.LevelInfo
}
