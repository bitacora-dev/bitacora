package collector

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/oklog/ulid/v2"
)

// Event types the runtime reports through EventReporter (ADR-0006
// vocabulary, agent.* namespace). DisabledEventType is shared with the
// start-up path (EmitDisabledEvents); the stage attribute tells them apart.
const (
	DisabledEventType  = disabledEventType
	FailingEventType   = "agent.collector_failing"
	RecoveredEventType = "agent.collector_recovered"
)

// Values of the "stage" attribute of agent.collector_disabled.
const (
	// DisabledStageStartup: the collector never ran (missing capability or
	// failed Init). Events from agents older than this attribute carry no
	// stage and mean the same thing.
	DisabledStageStartup = "startup"
	// DisabledStageRuntime: the collector ran and the runtime stopped it
	// (ADR-0007, rule 2). Since ADR-0036 the runtime retries it after a
	// cool-down; the event's next_retry attribute says when. An agent
	// restart still brings it back at once.
	DisabledStageRuntime = "runtime"
)

// DefaultReminderInterval is the most often a collector that keeps failing
// is reported again after its first failure: one journal line and one event
// per state change, plus at most one reminder per interval. A collector
// whose cool-down retries keep failing is likewise reported disabled at most
// once per interval (ADR-0036).
const DefaultReminderInterval = time.Hour

// maxReasonBytes caps a reason in journal lines and event attributes; a
// collector error can wrap an arbitrarily long payload.
const maxReasonBytes = 300

// TimeoutError is what the runtime reports when Collect does not return
// before its hard timeout (ADR-0007, rule 2).
type TimeoutError struct {
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("collect exceeded timeout %s", e.Timeout)
}

// EventReporter implements Events: it turns the runtime's lifecycle
// notifications into one journal line (through Logf) and one event
// (through Sink) per state change, rate-limited so a collector failing on
// every cycle cannot flood either. A nil Sink or Logf only drops that
// output; nothing here panics.
type EventReporter struct {
	Sink   Sink
	HostID string
	Logf   func(format string, args ...any)
	// Now is the injected wall clock (ADR-0007, rule 8). Nil means time.Now.
	Now func() time.Time
	// ReminderInterval overrides DefaultReminderInterval when positive.
	ReminderInterval time.Duration

	mu     sync.Mutex
	health map[string]*collectorHealth
}

type collectorHealth struct {
	lateLogged  bool
	failing     bool
	disabled    bool
	kind        string
	since       time.Time
	lastReport  time.Time
	consecutive int
	// lastDisabledReport is when the current disable was last written to
	// the journal and sent as an event.
	lastDisabledReport time.Time
}

const (
	kindError   = "error"
	kindTimeout = "timeout"
)

// CollectorError implements Events.
func (r *EventReporter) CollectorError(name string, err error) {
	if r == nil || err == nil {
		return
	}
	kind := kindError
	var timeout *TimeoutError
	if errors.As(err, &timeout) {
		kind = kindTimeout
	}
	reason := sanitizeReason(err.Error())

	r.mu.Lock()
	h := r.state(name)
	if h.disabled {
		r.mu.Unlock()
		return
	}
	now := r.now()
	h.consecutive++
	reminder := false
	switch {
	case !h.failing || h.kind != kind:
		if !h.failing {
			h.since = now
		}
		h.failing = true
		h.kind = kind
	case now.Sub(h.lastReport) >= r.reminderInterval():
		reminder = true
	default:
		r.mu.Unlock()
		return
	}
	h.lastReport = now
	consecutive := h.consecutive
	since := h.since
	r.mu.Unlock()

	what := "failing"
	if kind == kindTimeout {
		what = "timed out"
	}
	prefix := ""
	if reminder {
		prefix = "still "
	}
	r.logf("collector %q %s%s: %s (consecutive failures: %d, since %s)",
		name, prefix, what, reason, consecutive, since.UTC().Format(time.RFC3339))
	r.emit(Event{
		Type:        FailingEventType,
		Severity:    schema.SeverityWarn,
		Title:       fmt.Sprintf("collector %q %s%s: %s", name, prefix, what, reason),
		Fingerprint: FailingEventType + ":" + name,
		Attrs: Labels{
			"collector":   name,
			"kind":        kind,
			"reason":      reason,
			"consecutive": strconv.Itoa(consecutive),
			"since":       since.UTC().Format(time.RFC3339),
			"reminder":    strconv.FormatBool(reminder),
		},
	}, now)
}

// CollectorRecovered implements Events. Only a collector that was reported
// as failing, or disabled and then brought back by a retry (ADR-0036),
// produces output, and only once.
func (r *EventReporter) CollectorRecovered(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	h := r.state(name)
	if !h.failing && !h.disabled {
		r.mu.Unlock()
		return
	}
	now := r.now()
	failures := h.consecutive
	since := h.since
	retried := h.disabled
	// Keep the late-result diagnostic bounded across repeated retry recoveries.
	lateLogged := retried && h.lateLogged
	*h = collectorHealth{lateLogged: lateLogged}
	r.mu.Unlock()

	attrs := Labels{
		"collector": name,
		"failures":  strconv.Itoa(failures),
		"since":     since.UTC().Format(time.RFC3339),
	}
	title := fmt.Sprintf("collector %q recovered after %d failures", name, failures)
	if retried {
		attrs["retried"] = "true"
		title = fmt.Sprintf("collector %q recovered: a retry after its cool-down succeeded", name)
		r.logf("collector %q recovered after a retry; stopped since %s", name, since.UTC().Format(time.RFC3339))
	} else {
		r.logf("collector %q recovered after %d failures since %s", name, failures, since.UTC().Format(time.RFC3339))
	}
	r.emit(Event{
		Type:        RecoveredEventType,
		Severity:    schema.SeverityInfo,
		Title:       title,
		Fingerprint: FailingEventType + ":" + name,
		Attrs:       attrs,
	}, now)
}

// CollectorLateResult records a timed-out call's eventual outcome even when
// its loop has already stopped. It does not emit another lifecycle event.
func (r *EventReporter) CollectorLateResult(name string, err error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	h := r.state(name)
	if h.lateLogged {
		r.mu.Unlock()
		return
	}
	h.lateLogged = true
	r.mu.Unlock()
	if err != nil {
		r.logf("collector %q returned after cancellation: %s", name, sanitizeReason(err.Error()))
		return
	}
	r.logf("collector %q returned after cancellation", name)
}

// CollectorDisabled implements Events for the runtime stage: the collector
// ran and the runtime stopped it until retryAt (ADR-0036). The first disable
// is always reported, as is a disable after a recovery; repeated disables of
// a collector whose retries keep failing are reported at most once per
// reminder interval, each saying when the next retry is. A zero retryAt
// means no retry is scheduled and only a restart resumes the collector. The
// start-up stage goes through EmitDisabledEvents instead.
func (r *EventReporter) CollectorDisabled(name, reason string, retryAt time.Time) {
	if r == nil {
		return
	}
	reason = sanitizeReason(reason)
	r.mu.Lock()
	h := r.state(name)
	now := r.now()
	if h.disabled && now.Sub(h.lastDisabledReport) < r.reminderInterval() {
		r.mu.Unlock()
		return
	}
	if !h.failing && !h.disabled {
		h.since = now
	}
	h.disabled = true
	h.lastDisabledReport = now
	failures := h.consecutive
	r.mu.Unlock()

	attrs := Labels{
		"collector": name,
		"reason":    reason,
		"stage":     DisabledStageRuntime,
		"failures":  strconv.Itoa(failures),
	}
	if retryAt.IsZero() {
		r.logf("collector %q disabled until the agent restarts: %s (consecutive failures: %d)", name, reason, failures)
		r.emit(Event{
			Type:        DisabledEventType,
			Fingerprint: FailingEventType + ":" + name,
			Severity:    schema.SeverityWarn,
			Title:       fmt.Sprintf("collector %q stopped by the agent: %s; restart the agent to resume it", name, reason),
			Attrs:       attrs,
		}, now)
		return
	}
	next := retryAt.UTC().Format(time.RFC3339)
	attrs["next_retry"] = next
	r.logf("collector %q disabled: %s (consecutive failures: %d); next retry around %s", name, reason, failures, next)
	r.emit(Event{
		Type:        DisabledEventType,
		Fingerprint: FailingEventType + ":" + name,
		Severity:    schema.SeverityWarn,
		Title:       fmt.Sprintf("collector %q stopped by the agent: %s; it will be retried around %s, or restart the agent to resume it now", name, reason, next),
		Attrs:       attrs,
	}, now)
}

func (r *EventReporter) state(name string) *collectorHealth {
	if r.health == nil {
		r.health = map[string]*collectorHealth{}
	}
	h, ok := r.health[name]
	if !ok {
		h = &collectorHealth{}
		r.health[name] = h
	}
	return h
}

func (r *EventReporter) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *EventReporter) reminderInterval() time.Duration {
	if r.ReminderInterval > 0 {
		return r.ReminderInterval
	}
	return DefaultReminderInterval
}

func (r *EventReporter) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

// Lifecycle transitions are rare and rate-limited; synchronous emission preserves their ordering in the WAL.
func (r *EventReporter) emit(e Event, now time.Time) {
	if r.Sink == nil {
		return
	}
	e.ID = ulid.Make().String()
	e.TS = now
	e.HostID = r.HostID
	e.Source = "agent"
	e.Schema = schema.CurrentSchemaVersion
	r.Sink.Event(e)
}

var (
	// /home/<user>/… and /Users/<user>/…: a user name is personal data.
	userHomePath = regexp.MustCompile(`(/home|/Users)/[^/\s:;"']+`)
	// scheme://user:password@host → scheme://<redacted>@host
	urlUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)[^/\s@]+@`)
	// token=…, password: …, Bearer … and the like.
	secretValue = regexp.MustCompile(`(?i)\b(token|access_token|password|passwd|secret|api[_-]?key|bearer)(\s*[=:]\s*|\s+)[^\s&;,"']+`)
)

// sanitizeReason keeps an error useful for an operator while dropping what
// must not leave the host in a journal line or an event: user names in home
// paths and credentials embedded in URLs or key=value pairs. The result is
// capped at maxReasonBytes.
func sanitizeReason(reason string) string {
	reason = userHomePath.ReplaceAllString(reason, "$1/<user>")
	reason = urlUserinfo.ReplaceAllString(reason, "$1<redacted>@")
	reason = secretValue.ReplaceAllString(reason, "$1=<redacted>")
	if len(reason) > maxReasonBytes {
		cut := maxReasonBytes
		// Do not split a multi-byte rune.
		for cut > 0 && reason[cut]&0xC0 == 0x80 {
			cut--
		}
		reason = reason[:cut] + "…"
	}
	return reason
}
