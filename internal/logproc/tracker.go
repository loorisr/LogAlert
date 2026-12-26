package logproc

import (
	"sync"
	"time"

	"github.com/loorisr/logalert/internal/config"
)

// Tracker implements trigger_cooldown and trigger_on.
type Tracker struct {
	mu      sync.Mutex
	last    map[string]time.Time
	history map[string][]time.Time
}

func NewTracker() *Tracker {
	return &Tracker{last: map[string]time.Time{}, history: map[string][]time.Time{}}
}

// Allow records a match and reports whether the trigger may fire: it must be
// off cooldown and, with trigger_on, have matched often enough recently.
func (t *Tracker) Allow(key string, cooldown int, on *config.TriggerOn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if last, ok := t.last[key]; ok && now.Sub(last) < time.Duration(cooldown)*time.Second {
		return false
	}
	if on == nil {
		return true
	}
	cutoff := now.Add(-time.Duration(on.Timeframe) * time.Second)
	recent := t.history[key][:0]
	for _, ts := range t.history[key] {
		if ts.After(cutoff) {
			recent = append(recent, ts)
		}
	}
	recent = append(recent, now)
	if len(recent) >= on.Count {
		delete(t.history, key)
		return true
	}
	t.history[key] = recent
	return false
}

// Fired starts the cooldown.
func (t *Tracker) Fired(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last[key] = time.Now()
}
