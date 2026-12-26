package monitor

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const quiet = "settings: {system_notifications: {monitor_event: false}}\n"

func TestLifeOfAContainer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := f.docker
	web := d.create("web", nil)
	d.start(web, "ERROR before LogAlert")
	other := d.create("other", nil)
	d.start(other)
	f.run(`
containers:
  rules:
    - container_name: web
      keywords: [{keyword: ERROR, trigger_cooldown: 0}]
      container_events: [start, crash, die, destroy]
`)
	if got := f.m.Summary(); got != "✅ Monitored containers (1):\n - web" {
		t.Errorf("summary: %q", got)
	}
	f.inbox.none()

	d.log(web, "ERROR one", "fine")
	d.log(other, "ERROR ignored")
	f.inbox.take("'ERROR' was found in web | ERROR one")

	// The last lines before the end are not lost.
	d.log(web, "ERROR last")
	d.exit(web, 1)
	f.inbox.take("'ERROR' was found in web | ERROR last", "Container 'web' crashed | Container 'web' exited unexpectedly. Exit code: 1.")
	f.eventually("web inactive", func() bool { return strings.Contains(f.m.Summary(), "No containers") })

	// Nor the first ones, and old lines are not read again.
	d.start(web, "ERROR first")
	f.inbox.take("'ERROR' was found in web | ERROR first", "Container 'web' started | Container 'web' was started.",
		"LogAlert | Monitoring new container: web")
	d.exit(web, 0)
	f.inbox.take("Container 'web' exited | Container 'web' exited. Exit code: 0.")
	d.remove(web)
	f.inbox.take("Container 'web' removed | Container 'web' was removed.")

	// A short-lived container is read entirely.
	job := d.create("web", nil)
	d.start(job, "ERROR in job")
	d.exit(job, 0)
	f.inbox.take("'ERROR' was found in web | ERROR in job", "Container 'web' started | Container 'web' was started.",
		"Container 'web' exited | Container 'web' exited. Exit code: 0.", "LogAlert | Monitoring new container: web")
}

func TestCooldownSurvivesAnUpdate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := f.docker
	web := d.create("web", nil)
	d.start(web)
	f.run(quiet + "containers: {rules: [{container_name: web, keywords: [{keyword: ERROR, trigger_cooldown: 100}]}]}")
	d.log(web, "ERROR one")
	f.inbox.take("'ERROR' was found in web | ERROR one")
	d.exit(web, 0)
	d.remove(web)
	web = d.create("web", nil)
	d.start(web, "ERROR two")
	f.inbox.none()
}

func TestLabels(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := f.docker
	f.run(quiet)
	web := d.create("web", map[string]string{"loggifly.monitor": "true", "loggifly.keywords": "ERROR", "loggifly.container_events": "destroy"})
	d.start(web, "ERROR one")
	f.inbox.take("'ERROR' was found in web | ERROR one")
	// Never started, only the event tells its labels.
	never := d.create("never", map[string]string{"loggifly.monitor": "true", "loggifly.container_events": "destroy"})
	d.remove(never)
	f.inbox.take("Container 'never' removed | Container 'never' was removed.")
}

func TestDisconnection(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := f.docker
	stable, gone := d.create("stable", nil), d.create("gone", nil)
	d.start(stable)
	d.start(gone)
	f.run(quiet + `
containers:
  rules:
    - {container_name: "*", keywords: [{keyword: ERROR, trigger_cooldown: 0}], container_events: [start, crash, destroy]}
`)
	d.log(stable, "ERROR 1")
	f.inbox.take("'ERROR' was found in stable | ERROR 1")

	d.disconnect()
	f.eventually("disconnected", func() bool { return !f.m.Connected() })
	if got := f.m.Summary(); !strings.HasPrefix(got, "❌ Cannot connect to Docker (tcp://") {
		t.Errorf("summary: %q", got)
	}
	d.log(stable, "ERROR 2", "ERROR 3")
	d.exit(gone, 7)
	d.remove(gone)
	fresh := d.create("fresh", nil)
	d.start(fresh, "ERROR offline")
	d.up()

	// Everything that happened is reported once, but not what happened before.
	f.inbox.take(
		"'ERROR' was found in stable | ERROR 2", "'ERROR' was found in stable | ERROR 3",
		"Container 'gone' crashed | Container 'gone' exited unexpectedly. Exit code: 7.",
		"Container 'gone' removed | Container 'gone' was removed.",
		"Container 'fresh' started | Container 'fresh' was started.",
		"'ERROR' was found in fresh | ERROR offline",
	)
	d.log(stable, "ERROR 4")
	d.log(fresh, "ERROR 5")
	f.inbox.take("'ERROR' was found in stable | ERROR 4", "'ERROR' was found in fresh | ERROR 5")
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	if len(f.m.byID) != 2 {
		t.Errorf("%d containers are remembered", len(f.m.byID))
	}
}

func TestReload(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := f.docker
	a, b := d.create("a", nil), d.create("b", nil)
	d.start(a)
	d.start(b)
	f.run(quiet + "containers: {rules: [{container_name: a, keywords: [{keyword: ERROR, trigger_cooldown: 0}]}]}")
	d.log(a, "ERROR a1")
	d.log(b, "ERROR b1")
	f.inbox.take("'ERROR' was found in a | ERROR a1")

	f.m.Reload(t.Context(), parse(t, f.inbox, quiet+"containers: {rules: [{container_name: b, keywords: [{keyword: ERROR, trigger_cooldown: 0}]}]}"))
	f.settle()
	if got := f.m.Summary(); got != "✅ Monitored containers (1):\n - b" {
		t.Errorf("summary: %q", got)
	}
	d.log(a, "ERROR a2")
	d.log(b, "ERROR b2")
	f.inbox.take("'ERROR' was found in b | ERROR b2")

	// Back again: the lines written meanwhile are ignored.
	f.m.Reload(t.Context(), parse(t, f.inbox, quiet+"containers: {rules: [{container_name: '*', keywords: [{keyword: ERROR, trigger_cooldown: 0}]}]}"))
	f.settle()
	f.inbox.none()
	d.log(a, "ERROR a3")
	d.log(b, "ERROR b3")
	f.inbox.take("'ERROR' was found in a | ERROR a3", "'ERROR' was found in b | ERROR b3")
}

func TestRestartAction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := f.docker
	web := d.create("web", nil)
	d.start(web)
	f.run(quiet + `
containers:
  rules:
    - container_name: web
      keywords: [{keyword: FATAL, container_action: restart, container_action_cooldown: 60, trigger_cooldown: 0}]
`)
	d.log(web, "FATAL one")
	f.inbox.take("'FATAL' was found in web (web has been restarted!) | FATAL one")
	d.log(web, "FATAL two")
	f.inbox.take("'FATAL' was found in web (Action 'restart' for container 'web' is on cooldown.) | FATAL two")
	if n := d.called("POST /containers/" + web.id + "/restart"); n != 1 {
		t.Errorf("restarted %d times", n)
	}
}

func TestBuffersAreFlushedAtShutdown(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := f.docker
	web := d.create("web", nil)
	d.start(web)
	f.run(quiet + `
containers:
  rules:
    - container_name: web
      keywords: [{keyword: ERROR, buffer: {seconds: 100}}]
      container_events: [{event: crash, buffer: {seconds: 100}}]
`)
	d.log(web, "ERROR one", "ERROR two")
	d.exit(web, 1)
	d.start(web)
	d.exit(web, 1)
	f.settle()
	f.inbox.none()
	f.stop()
	got := f.inbox.messages
	slices.Sort(got)
	if len(got) != 2 || !strings.Contains(got[0], "ERROR one\nERROR two") || !strings.HasPrefix(got[1], "Container 'web' crashed") || !strings.Contains(got[1], "2 times") {
		t.Errorf("got %q", got)
	}
}

func TestUnreadableLogs(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := f.docker
	web := d.create("web", nil)
	web.logStatus = 501
	d.start(web)
	f.run(quiet + "containers: {rules: [{container_name: web, keywords: [ERROR], container_events: [crash]}]}")
	before := d.called("GET /containers/" + web.id + "/logs")
	time.Sleep(1500 * time.Millisecond)
	if n := d.called("GET /containers/" + web.id + "/logs"); n != before {
		t.Errorf("%d requests for logs, then %d", before, n)
	}
	d.exit(web, 2)
	f.inbox.take("Container 'web' crashed | Container 'web' exited unexpectedly. Exit code: 2.")
}

func TestParseHosts(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "docker.sock")
	got, err := ParseHosts(" tcp://a:2375|nas , ,tcp://b:2376", socket)
	if err != nil || !slices.Equal(got, []Host{{"tcp://a:2375", "nas"}, {"tcp://b:2376", ""}}) {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := ParseHosts("", socket); err == nil {
		t.Error("no error without any host")
	}
}
