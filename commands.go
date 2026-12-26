package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/loorisr/logalert/internal/config"
	"github.com/loorisr/logalert/internal/logproc"
	"github.com/loorisr/logalert/internal/monitor"
	"github.com/loorisr/logalert/internal/notify"
	"github.com/loorisr/logalert/internal/render"
)

func validate() int {
	cfg, err := loadConfig(config.Path())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Print(cfg.YAML())
	fmt.Fprintln(os.Stderr, "\nThe configuration is valid.")
	return 0
}

// test shows what log lines would trigger for a container, without Docker.
func test(args []string) int {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	name := fs.String("container", "", "container name")
	service := fs.String("service", "", "swarm service name")
	stack := fs.String("stack", "", "swarm stack name")
	host := fs.String("host", "", "Docker host name, for rules with a scope")
	send := fs.Bool("send", false, "really send the notifications")
	labels := map[string]string{}
	fs.Func("label", "container label key=value, repeatable", func(s string) error {
		k, v, _ := strings.Cut(s, "=")
		labels[k] = v
		return nil
	})
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: logalert test --container NAME [options] \"log line\"...\n\nWithout a line, the lines are read from the standard input.\n\nOptions:")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *name == "" {
		*name = *service
	}
	if *name == "" {
		fs.Usage()
		return 2
	}
	cfg, err := loadConfig(config.Path())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ct := config.Container{Name: *name, Labels: labels, Service: *service, Stack: *stack}
	d := cfg.Resolve(ct, *host)
	if d.Target == nil {
		fmt.Printf("%s is not monitored: %s\n", *name, d.Reason)
		return 1
	}
	fmt.Printf("%s is monitored (%s): %d keywords, %d events\n", *name, d.Reason, len(d.Target.Keywords), len(d.Target.Events))

	code, count := 0, 0
	sender := notify.NewSender()
	p := logproc.New(slog.Default(), func(m logproc.Match) {
		count++
		c := &render.Context{
			Target: *name, ContainerName: *name, ContainerID: strings.Repeat("0", 64), Image: "image", Hostname: *host,
			Swarm: ct.IsSwarm(), Service: *service, Stack: *stack,
			Entry: m.Entry, Keywords: m.Keywords, Groups: m.Groups, BufferedLines: new(1),
		}
		if b := m.Buffer; b != nil {
			c.BufferMatches, c.BufferSeconds, c.BufferedLines = &b.Matches, &b.Seconds, &b.Lines
		}
		delivery := cfg.ForDelivery(m.Settings)
		msg := monitor.Compose(cfg, m.Settings, c)
		fmt.Printf("\n--- notification %d (%s)\nTitle:   %s\nMessage: %s\n", count, strings.Join(notify.Channels(delivery), ", "),
			msg.Title, strings.ReplaceAll(msg.Body, "\n", "\n         "))
		if a := m.Trigger.ContainerAction; a != "" {
			fmt.Println("Action: ", a, "(not run by this command)")
		}
		for _, a := range m.Trigger.OliveTinActions {
			fmt.Println("OliveTin:", a.ID, "(not run by this command)")
		}
		if *send && !config.Val(m.Settings.DisableTriggerNotifications) {
			if err := sender.Send(context.Background(), slog.Default(), delivery, msg); err != nil {
				code = 1
			}
		}
	})
	p.Configure(d.Target, cfg.App.MultiLineEntries)
	if fs.NArg() > 0 {
		for _, l := range fs.Args() {
			p.Line(l)
		}
	} else {
		in := bufio.NewReader(os.Stdin)
		for {
			line, err := in.ReadString('\n')
			p.Line(line)
			if err == io.EOF {
				break
			} else if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
	}
	p.Flush()
	if count == 0 {
		fmt.Println("\nNothing would be triggered.")
	}
	return code
}
