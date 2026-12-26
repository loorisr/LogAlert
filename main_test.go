package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// capture returns what fn prints on the standard output.
func capture(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		out, _ := io.ReadAll(r)
		done <- string(out)
	}()
	fn()
	os.Stdout = stdout
	w.Close()
	return <-done
}

func setup(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_PATH", path)
	t.Setenv("HEARTBEAT_PATH", filepath.Join(dir, "heartbeat"))
	return path
}

func TestLogger(t *testing.T) {
	var b bytes.Buffer
	level := new(slog.LevelVar)
	log := slog.New(&logHandler{mu: new(sync.Mutex), out: &b, level: level}).With("container", "web")
	log.Debug("hidden")
	log.Info("found", "keywords", []string{"a b"}, "empty", "", "error", error(nil))
	log.Error("bad", "error", errors.New("no\nway"), "text", "two\nlines\n")
	lines := strings.SplitAfter(b.String(), "\n")
	for i, l := range lines[:2] {
		lines[i] = l[min(len(l), 20):]
	}
	want := "INFO  found container=web keywords=\"[a b]\"\nERROR bad container=web error=\"no\\nway\"\ntwo\nlines\n"
	if got := strings.Join(lines, ""); got != want {
		t.Errorf("got %q", got)
	}
}

func TestHealthcheck(t *testing.T) {
	setup(t, "")
	t.Setenv("HEARTBEAT_INTERVAL", "10")
	if healthcheck() == 0 {
		t.Error("healthy without a heartbeat")
	}
	path := heartbeatPath()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if healthcheck() != 0 {
		t.Error("unhealthy with a recent heartbeat")
	}
	old := time.Now().Add(-16 * time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if healthcheck() == 0 {
		t.Error("healthy with an old heartbeat")
	}
	t.Setenv("ENABLE_HEALTHCHECK", "false")
	if healthcheck() != 0 {
		t.Error("the healthcheck is not disabled")
	}
}

func TestInvalidConfig(t *testing.T) {
	path := setup(t, "notifications: {apprise: {url: 'discord://hush1/hush2'}}\nglobal: {keywords: [{keyword: a, webhook_url: 'nope://hush3'}]}\n")
	_, err := loadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "discord") || !strings.Contains(err.Error(), "webhook") || strings.Contains(err.Error(), "hush") {
		t.Errorf("got %v", err)
	}
	t.Setenv("STRICT_CONFIG", "false")
	if _, err := loadConfig(path); err != nil {
		t.Errorf("lenient mode: %v", err)
	}
}

func TestExampleConfig(t *testing.T) {
	t.Setenv("CONFIG_PATH", "config.example.yaml")
	out := capture(t, func() {
		if validate() != 0 {
			t.Error("the example is invalid")
		}
	})
	if strings.Contains(out, "password@") || strings.Contains(out, "APPTOKEN") {
		t.Errorf("secrets are shown:\n%s", out)
	}
	out = capture(t, func() {
		if test([]string{"--container", "vaultwarden", "Username or password is incorrect. Try again. IP: 10.0.0.7. Username: x"}) != 0 {
			t.Error("the test command failed")
		}
	})
	if !strings.Contains(out, "Title:   Vaultwarden: failed login\nMessage: From 10.0.0.7\n") {
		t.Errorf("got\n%s", out)
	}
}

// A host that does not answer must not delay the shutdown.
func TestStopWhileConnecting(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	setup(t, "global: {keywords: [ERROR]}")
	t.Setenv("DOCKER_HOST", "tcp://"+silent.Addr().String())
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	a.monitors = a.monitors[:1] // not the local Docker, if any
	stopping := make(chan struct{})
	time.AfterFunc(100*time.Millisecond, func() { close(stopping) })
	begin := time.Now()
	a.start(stopping)
	a.stop()
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("stopped after %v", d)
	}
}
