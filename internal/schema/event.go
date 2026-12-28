// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"fmt"
	"strings"
	"time"
)

// Event is a discrete, significant fact — the piece that makes timeline
// correlation possible (ADR-0006).
type Event struct {
	ID          string       `json:"id"`
	TS          time.Time    `json:"ts"`
	TSReceived  time.Time    `json:"ts_received,omitempty"`
	HostID      string       `json:"host_id"`
	Source      string       `json:"source"`
	Type        string       `json:"type"`
	Severity    Severity     `json:"severity"`
	Title       string       `json:"title"`
	Subject     EventSubject `json:"subject,omitempty"`
	Attrs       Labels       `json:"attrs,omitempty"`
	Fingerprint string       `json:"fingerprint,omitempty"`
	LogRefs     []LogRef     `json:"log_refs,omitempty"`
	Schema      int          `json:"schema"`
}

// Validate enforces the ADR-0006 required fields and conventions.
func (e Event) Validate() error {
	if e.ID == "" {
		return fmt.Errorf("event: id is required")
	}
	if err := ValidateHostID(e.HostID); err != nil {
		return fmt.Errorf("event %q: %w", e.ID, err)
	}
	if e.TS.IsZero() {
		return fmt.Errorf("event %q: ts is required", e.ID)
	}
	if e.Source == "" {
		return fmt.Errorf("event %q: source is required", e.ID)
	}
	if e.Type == "" || !strings.Contains(e.Type, ".") {
		return fmt.Errorf("event %q: type must be non-empty and namespaced (e.g. %q), got %q", e.ID, "kernel.segfault", e.Type)
	}
	if !e.Severity.valid() {
		return fmt.Errorf("event %q: invalid severity %q", e.ID, e.Severity)
	}
	if e.Title == "" {
		return fmt.Errorf("event %q: title is required", e.ID)
	}
	if e.Schema < 1 {
		return fmt.Errorf("event %q: schema must be >= 1", e.ID)
	}
	return nil
}

// Accepted event timestamp window, relative to hub time. Events live in one
// SQLite file per calendar month, created on first write, so an agent-chosen
// timestamp must not be able to create a file per arbitrary month, and
// hub-side state keyed by event time must not be steerable by a far-past or
// far-future stamp. The agent buffers undelivered batches for 2 h by default
// (agentbuffer.DefaultMaxAge), so a 7-day past window keeps backfill after an
// outage (even with a larger configured buffer) untouched; the small future
// allowance covers clock skew.
//
// An event outside the window is NOT dropped (a host with a wrong clock, an
// RTC-less board booting in 1970 or a pstore crash dump would be lost for
// good): it is kept, stamped with the hub's receive time, and carries its
// original timestamp in Attrs[AttrOriginalTS].
const (
	MaxEventAge    = 7 * 24 * time.Hour
	MaxEventFuture = time.Hour

	// AttrOriginalTS holds the agent-supplied timestamp (RFC 3339, UTC) of an
	// event whose time was outside the accepted window and was replaced by
	// the hub's receive time.
	AttrOriginalTS = "ts_original"
)

// EventTimeOutOfWindow reports whether ts is outside the accepted window
// around now (the hub's clock).
func EventTimeOutOfWindow(ts, now time.Time) bool {
	return ts.Before(now.Add(-MaxEventAge)) || ts.After(now.Add(MaxEventFuture))
}

// ClampEventTime keeps e.TS inside [now-MaxEventAge, now+MaxEventFuture],
// where now is the hub's own clock. An out-of-window event gets TS = now and
// its original timestamp in Attrs[AttrOriginalTS]. It reports whether the
// event was clamped. The event ID is untouched, so a retried batch stays
// idempotent.
//
// AttrOriginalTS is reserved: a client-supplied value is always dropped, so
// its presence means "clamped by the hub". The Attrs map is copied, never
// mutated in place.
func ClampEventTime(e *Event, now time.Time) bool {
	clamped := EventTimeOutOfWindow(e.TS, now)
	_, forged := e.Attrs[AttrOriginalTS]
	if !clamped && !forged {
		return false
	}
	attrs := make(Labels, len(e.Attrs)+1)
	for k, v := range e.Attrs {
		if k != AttrOriginalTS {
			attrs[k] = v
		}
	}
	if clamped {
		attrs[AttrOriginalTS] = e.TS.UTC().Format(time.RFC3339Nano)
		e.TS = now
	}
	if len(attrs) == 0 {
		attrs = nil
	}
	e.Attrs = attrs
	return clamped
}
