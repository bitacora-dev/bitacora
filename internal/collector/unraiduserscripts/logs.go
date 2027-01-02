package unraiduserscripts

import (
	"bytes"
	"time"
)

// logTailBytes is how much of the end of a run log is read (ADR-0034
// section 1): one reused buffer, never more.
const logTailBytes = 64 << 10

// markerLayout is the plugin's date format, PHP "M d, Y  H:i.s": two spaces
// before the time and a dot before the seconds, with no zone. The owner saw
// exactly "Script Starting Dec 31, 2026  15:00.01" on their Unraid host.
const markerLayout = "Jan 02, 2006  15:04.05"

var (
	prefixStart  = []byte("Script Starting ")
	prefixFinish = []byte("Script Finished ")
	lineAborted  = []byte("Execution was aborted by user")
)

type markerKind int

const (
	markerNone markerKind = iota
	markerStart
	markerFinish
	markerAbort
)

func (k markerKind) String() string {
	return [...]string{"none", "start", "finish", "abort"}[k]
}

// parseMarker recognises the three marker lines by exact match of their
// format; anything else is markerNone and is discarded by the caller. The
// date is read in loc, the host's zone: the plugin writes it in the host's
// zone (PHP's CLI default answers UTC, so it is not inferred from PHP).
func parseMarker(line []byte, loc *time.Location) (markerKind, time.Time) {
	if bytes.Equal(line, lineAborted) {
		return markerAbort, time.Time{}
	}
	kind := markerNone
	var rest []byte
	switch {
	case bytes.HasPrefix(line, prefixStart):
		kind, rest = markerStart, line[len(prefixStart):]
	case bytes.HasPrefix(line, prefixFinish):
		kind, rest = markerFinish, line[len(prefixFinish):]
	default:
		return markerNone, time.Time{}
	}
	if len(rest) != len(markerLayout) {
		return markerNone, time.Time{}
	}
	t, err := time.ParseInLocation(markerLayout, string(rest), loc)
	// ParseInLocation accepts a month in any case; the plugin writes "Dec".
	if err != nil || t.Format(markerLayout) != string(rest) {
		return markerNone, time.Time{}
	}
	return kind, t
}

// run is one execution seen in a log.
type run struct {
	start    time.Time
	finish   time.Time // zero when no Finished marker closed it
	aborted  bool
	closed   bool // a Finished or an abort closed it
	abortEnd time.Time
}

// parseRuns extracts the runs from the tail of a log. tail holds the last
// bytes of the file; partial is true when it does not start at the
// beginning of the file, so its first line may be cut and is dropped.
// mtime is the log's modification time, the approximate end of an aborted
// run that is the last thing in the log (ADR-0034 section 2); an aborted run
// followed by another start ends, approximately, at that start.
//
// Runs are paired in order: a Finished or an abort closes the most recent
// open run; a start while another run is open leaves that one with no
// close. The plugin has no lock against overlapping runs of one script, and
// their markers cannot be told apart.
func parseRuns(tail []byte, partial bool, mtime time.Time, loc *time.Location) []run {
	if partial {
		if i := bytes.IndexByte(tail, '\n'); i >= 0 {
			tail = tail[i+1:]
		} else {
			return nil
		}
	}
	var runs []run
	for len(tail) > 0 {
		var line []byte
		if i := bytes.IndexByte(tail, '\n'); i >= 0 {
			line, tail = tail[:i], tail[i+1:]
		} else {
			line, tail = tail, nil
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		kind, when := parseMarker(line, loc)
		switch kind {
		case markerStart:
			if n := len(runs); n > 0 && runs[n-1].aborted && runs[n-1].abortEnd.IsZero() {
				runs[n-1].abortEnd = when
			}
			runs = append(runs, run{start: when})
		case markerFinish:
			if n := len(runs); n > 0 && !runs[n-1].closed {
				runs[n-1].closed = true
				if !when.Before(runs[n-1].start) {
					runs[n-1].finish = when
				}
			}
		case markerAbort:
			if n := len(runs); n > 0 && !runs[n-1].closed {
				runs[n-1].closed, runs[n-1].aborted = true, true
			}
		}
	}
	for i := range runs {
		if runs[i].aborted && runs[i].abortEnd.IsZero() {
			runs[i].abortEnd = mtime
		}
		if runs[i].aborted && runs[i].abortEnd.Before(runs[i].start) {
			runs[i].abortEnd = runs[i].start
		}
	}
	return runs
}

// dropFutureRuns removes the runs that start after horizon, the host clock
// plus schema.UserScriptMaxStartAhead. A marker that far ahead is forged or
// wrong ("Script Starting Dec 31, 2099 ..."); published, it would anchor the
// script's next_expected years ahead and the script would never be judged
// late again (ADR-0034; the hub applies the same rule). The log is parsed
// again only when it changes, so a run dropped for being a little ahead of
// a clock that later catches up is not recovered: the skew is wide enough
// that a correct host never hits it.
func dropFutureRuns(runs []run, horizon time.Time) []run {
	kept := runs[:0]
	for _, r := range runs {
		if r.start.After(horizon) {
			continue
		}
		// An end taken from a later, future marker is not believed either.
		if r.finish.After(horizon) {
			r.finish = time.Time{}
		}
		if r.aborted && r.abortEnd.After(horizon) {
			r.abortEnd = r.start
		}
		kept = append(kept, r)
	}
	return kept
}
