package hubpipeline

import (
	"container/list"
	"log/slog"
	"time"

	"github.com/bitacora-dev/bitacora/internal/alerting"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

const (
	// maxOccurrenceKeysPerHost bounds the windows one host_id can hold per
	// rule. Group-by values come from agent-supplied attributes, so each
	// host gets its own budget and a full host evicts its own least recently
	// seen key; it never stops tracking and never touches another host.
	maxOccurrenceKeysPerHost = 1000
	// maxOccurrencesPerKey bounds one window.
	maxOccurrencesPerKey = 10_000
)

// occurrenceTable holds the recent occurrences of one event rule per
// (rule, labels) key. All expiry and sweeping uses the hub clock passed in by
// the caller; event timestamps only decide what falls inside a key's own
// counting window, so a far-future or far-past stamp can only affect its own
// key.
type occurrenceTable struct {
	entries   map[string]*occEntry
	hosts     map[string]*list.List // per host, front = most recently seen
	lastSweep time.Time
	evictions uint64
	lastWarn  time.Time
}

type occEntry struct {
	key, host string
	times     []time.Time
	el        *list.Element
	touched   time.Time // hub clock
}

func newOccurrenceTable() *occurrenceTable {
	return &occurrenceTable{entries: map[string]*occEntry{}, hosts: map[string]*list.List{}}
}

func (t *occurrenceTable) len() int { return len(t.entries) }

func (t *occurrenceTable) hostLen(host string) int {
	if l := t.hosts[host]; l != nil {
		return l.Len()
	}
	return 0
}

func (t *occurrenceTable) maxKeyLen() int {
	m := 0
	for _, e := range t.entries {
		if len(e.times) > m {
			m = len(e.times)
		}
	}
	return m
}

func (t *occurrenceTable) remove(e *occEntry) {
	l := t.hosts[e.host]
	l.Remove(e.el)
	if l.Len() == 0 {
		delete(t.hosts, e.host)
	}
	delete(t.entries, e.key)
}

func (r *eventRule) observe(event schema.Event, labels map[string]string, hub time.Time) int {
	t := r.occurrences
	key := alerting.Fingerprint(r.ID, labels)
	window := time.Duration(r.Threshold.Window)
	cutoff := event.TS.Add(-window)

	// Hub-clock, time-gated sweep (at most once per window, at least a
	// minute apart): a key nothing has touched for longer than its window
	// cannot contribute to a count any more.
	gate := window
	if gate < time.Minute {
		gate = time.Minute
	}
	if hub.Sub(t.lastSweep) >= gate {
		t.lastSweep = hub
		for _, e := range t.entries {
			if hub.Sub(e.touched) >= gate+time.Minute {
				t.remove(e)
			}
		}
	}

	e := t.entries[key]
	if e == nil {
		host := labels["host_id"]
		l := t.hosts[host]
		if l == nil {
			l = list.New()
			t.hosts[host] = l
		}
		if l.Len() >= maxOccurrenceKeysPerHost {
			t.remove(l.Back().Value.(*occEntry))
			t.evictions++
			if hub.Sub(t.lastWarn) >= time.Minute {
				t.lastWarn = hub
				slog.Warn("hub pipeline: alert rule occurrence budget saturated; evicting least recently seen key", "rule_id", r.ID, "host_id", host, "limit", maxOccurrenceKeysPerHost, "evictions", t.evictions)
			}
			l = t.hosts[host]
			if l == nil {
				l = list.New()
				t.hosts[host] = l
			}
		}
		e = &occEntry{key: key, host: host}
		e.el = l.PushFront(e)
		t.entries[key] = e
	} else {
		t.hosts[e.host].MoveToFront(e.el)
	}
	e.touched = hub

	kept := e.times[:0]
	for _, at := range e.times {
		if !at.Before(cutoff) {
			kept = append(kept, at)
		}
	}
	kept = append(kept, event.TS)
	if len(kept) > maxOccurrencesPerKey {
		kept = append(kept[:0], kept[len(kept)-maxOccurrencesPerKey:]...)
	}
	e.times = kept
	return len(kept)
}
