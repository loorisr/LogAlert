package monitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/loorisr/logalert/internal/docker"
	"github.com/loorisr/logalert/internal/render"
)

func logfileName(lines int, target string) string {
	return fmt.Sprintf("last_%d_lines_from_%s.log", lines, target)
}

// actions runs container actions with a cooldown per container and action.
type actions struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (m *Monitor) perform(ctx context.Context, requested, self string, cooldown int) *render.Action {
	kind, target, ok := strings.Cut(requested, "@")
	kind, target = strings.ToLower(strings.TrimSpace(kind)), strings.TrimSpace(target)
	if !ok {
		target = self
	}
	out := &render.Action{Requested: requested, Type: kind, Target: target}
	log := m.log.With("action", kind, "container", target)

	key := kind + "@" + target
	start := func() bool {
		m.actions.mu.Lock()
		defer m.actions.mu.Unlock()
		if last, ok := m.actions.last[key]; ok && time.Since(last) < time.Duration(cooldown)*time.Second {
			return false
		}
		m.actions.last[key] = time.Now()
		return true
	}
	if !start() {
		log.Info("container action is on cooldown")
		out.Message = fmt.Sprintf("Action '%s' for container '%s' is on cooldown.", kind, target)
		return out
	}
	defer func() {
		m.actions.mu.Lock()
		m.actions.last[key] = time.Now()
		m.actions.mu.Unlock()
	}()

	message, err := m.act(ctx, kind, target)
	if err != nil {
		log.Error("container action failed", "error", err)
		out.Message = err.Error()
		return out
	}
	log.Info(message)
	out.Message, out.Succeeded = message, true
	return out
}

func (m *Monitor) act(ctx context.Context, kind, target string) (string, error) {
	c, err := m.client.Inspect(ctx, target)
	switch {
	case docker.IsNotFound(err):
		return "", fmt.Errorf("Failed to perform action: Container '%s' not found.", target) //nolint:staticcheck // shown to the user
	case err != nil:
		return "", explain(kind, target, err)
	case c.Config.Labels[labelServiceID] != "":
		return "", fmt.Errorf("Failed to %s %s: Container '%s' belongs to a swarm service.", kind, target, c.Name)
	case isSelf(c.ID):
		return "", fmt.Errorf("Failed to %s %s: LogAlert cannot perform actions on itself.", kind, target)
	case kind == "stop" && !c.State.Running:
		return "", fmt.Errorf("Did not stop %s, container is not running", c.Name)
	case kind == "start" && c.State.Running:
		return "", fmt.Errorf("Did not start %s, container is already running", c.Name)
	}
	if err := m.client.Do(ctx, kind, c.ID); err != nil {
		return "", explain(kind, c.Name, err)
	}
	return c.Name + " has been " + map[string]string{"stop": "stopped", "start": "started", "restart": "restarted"}[kind] + "!", nil
}

func explain(kind, name string, err error) error {
	reason := err.Error()
	switch {
	case docker.IsForbidden(err):
		reason = "Permission denied (403 Forbidden)"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "Operation timed out"
	}
	return fmt.Errorf("Failed to %s %s. %s", kind, name, reason)
}

var containerID = regexp.MustCompile(`/containers/(?:overlay-containers/)?([0-9a-f]{64})/`)

// selfIDs are the possible IDs of the container we run in.
var selfIDs = sync.OnceValue(func() []string {
	var ids []string
	if data, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			// Only our own files: /var/lib/docker may be mounted too.
			if !strings.Contains(line, " /etc/hostname ") && !strings.Contains(line, " /etc/hosts ") {
				continue
			}
			if m := containerID.FindStringSubmatch(line); m != nil {
				ids = append(ids, m[1])
			}
		}
	}
	if name, err := os.Hostname(); err == nil && len(name) == 12 {
		ids = append(ids, name)
	}
	return ids
})

func isSelf(id string) bool {
	for _, self := range selfIDs() {
		if strings.HasPrefix(id, self) {
			return true
		}
	}
	return false
}
