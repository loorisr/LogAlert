// LogAlert watches the logs and events of Docker containers and sends
// notifications. Its configuration is compatible with LoggiFly v2.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // the image has no time zone files

	"github.com/loorisr/logalert/internal/config"
)

var version = "dev"

const usage = `LogAlert %s

Usage: logalert [command]

  run          monitor the containers (default)
  validate     check the configuration and show the result, secrets hidden
  test         show what a log line would trigger:
                 logalert test --container NAME [--send] "log line"...
  healthcheck  exit with 0 when at least one Docker host is monitored
  version      show the version
`

var logLevel slog.LevelVar

func main() {
	slog.SetDefault(slog.New(&logHandler{mu: new(sync.Mutex), out: os.Stderr, level: &logLevel}))
	logLevel.Set(parseLevel(config.EnvOr("LOG_LEVEL", "INFO")))

	command := "run"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	var code int
	switch command {
	case "run":
		code = run()
	case "validate":
		code = validate()
	case "test":
		code = test(os.Args[2:])
	case "healthcheck":
		code = healthcheck()
	case "version", "--version", "-v":
		fmt.Println(version)
	case "help", "--help", "-h":
		fmt.Printf(usage, version)
	default:
		fmt.Fprintf(os.Stderr, usage, version)
		code = 2
	}
	os.Exit(code)
}

func run() int {
	// The heap is tiny: collecting more often costs nothing and saves memory.
	debug.SetGCPercent(50)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)

	slog.Info("LogAlert is starting", "version", version)
	a, err := newApp()
	if err != nil {
		slog.Error("cannot start", "text", err)
		// Slow down the restart loop of the container.
		select {
		case <-signals:
		case <-time.After(5 * time.Second):
		}
		return 1
	}
	stopping := make(chan struct{})
	go func() {
		<-signals
		close(stopping)
		<-signals
		os.Exit(1)
	}()
	a.start(stopping)
	<-stopping
	a.stop()
	return 0
}
