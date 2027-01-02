// Package cronexpr evaluates standard five-field cron expressions, and only
// those, for schedules the agent discovers (ADR-0034 section 2, amending
// ADR-0030: a cron evaluator is admitted in the agent, only for discovered
// schedules; manual declarations stay `every` only).
//
// Supported, exactly as ADR-0034 lists: five fields (minute, hour, day of
// month, month, day of week) with lists, ranges, steps and month and day
// names. Everything else is ErrNotUnderstood, never a guess: "@" shorthands,
// six-field lines, L/W/#/?/H, a step on a single value ("5/10"), Sunday as 7,
// and a day field that starts with "*" but is not exactly "*" ("*/n", "*,5")
// beside a restricted one (whether the two day fields are then ORed or
// ANDed differs between cron implementations). The caller
// shows the text and expects no date.
package cronexpr

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrNotUnderstood is wrapped by every Parse error.
var ErrNotUnderstood = errors.New("cron expression not understood")

// searchDays bounds Next: a leap day is at most eight years away (2096 ->
// 2104), and anything that does not fire within that span never does.
const searchDays = 8*366 + 1

// Schedule is a parsed expression. Each field is a bit set of the values it
// matches.
type Schedule struct {
	minute, hour, dom, month, dow uint64
	// domStar and dowStar are true when the field is exactly "*". When both
	// day fields are restricted a day matching either one matches (the
	// classic Vixie cron rule; that the owner's dcron agrees is one of the
	// read-only checks left to the owner).
	domStar, dowStar bool
}

type field struct {
	min, max int
	names    map[string]int
}

var (
	minuteField = field{min: 0, max: 59}
	hourField   = field{min: 0, max: 23}
	domField    = field{min: 1, max: 31}
	monthField  = field{min: 1, max: 12, names: map[string]int{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
		"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
	}}
	dowField = field{min: 0, max: 6, names: map[string]int{
		"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
	}}
)

// Parse reads a five-field expression. Fields are separated by spaces or
// tabs; leading and trailing blanks are ignored.
func Parse(expr string) (Schedule, error) {
	parts := strings.Fields(expr)
	if len(parts) != 5 {
		return Schedule{}, fmt.Errorf("%w: want 5 fields, got %d", ErrNotUnderstood, len(parts))
	}
	var s Schedule
	var err error
	if s.minute, err = minuteField.parse(parts[0]); err != nil {
		return Schedule{}, err
	}
	if s.hour, err = hourField.parse(parts[1]); err != nil {
		return Schedule{}, err
	}
	if s.dom, err = domField.parse(parts[2]); err != nil {
		return Schedule{}, err
	}
	if s.month, err = monthField.parse(parts[3]); err != nil {
		return Schedule{}, err
	}
	if s.dow, err = dowField.parse(parts[4]); err != nil {
		return Schedule{}, err
	}
	s.domStar, s.dowStar = parts[2] == "*", parts[4] == "*"
	// Vixie cron and dcron decide whether the day fields are ORed or ANDed
	// by the field's first character: a field that starts with "*" ("*/2",
	// "*,5") counts as a star there, so "0 0 *,5 * 1" runs only on Mondays,
	// while the classic rule reads it as restricted and ORs it. Such a field
	// beside a restricted one is not understood rather than guessed.
	domLeadStar := strings.HasPrefix(parts[2], "*") && !s.domStar
	dowLeadStar := strings.HasPrefix(parts[4], "*") && !s.dowStar
	if (domLeadStar && !s.dowStar) || (dowLeadStar && !s.domStar) {
		return Schedule{}, fmt.Errorf("%w: a day field starting with a wildcard beside a restricted one", ErrNotUnderstood)
	}
	return s, nil
}

func (f field) parse(text string) (uint64, error) {
	var set uint64
	for _, item := range strings.Split(text, ",") {
		bits, err := f.parseItem(item)
		if err != nil {
			return 0, err
		}
		set |= bits
	}
	return set, nil
}

func (f field) parseItem(item string) (uint64, error) {
	if item == "" {
		return 0, fmt.Errorf("%w: empty list item", ErrNotUnderstood)
	}
	rangePart, stepPart, stepped := strings.Cut(item, "/")
	lo, hi := f.min, f.max
	if rangePart != "*" {
		a, b, isRange := strings.Cut(rangePart, "-")
		var err error
		if lo, err = f.value(a); err != nil {
			return 0, err
		}
		hi = lo
		if isRange {
			if hi, err = f.value(b); err != nil {
				return 0, err
			}
			if hi < lo {
				return 0, fmt.Errorf("%w: reversed range %q", ErrNotUnderstood, item)
			}
		} else if stepped {
			return 0, fmt.Errorf("%w: step on a single value %q", ErrNotUnderstood, item)
		}
	}
	step := 1
	if stepped {
		n, err := strconv.Atoi(stepPart)
		if err != nil || n < 1 || n > f.max-f.min+1 || strconv.Itoa(n) != stepPart {
			return 0, fmt.Errorf("%w: step %q", ErrNotUnderstood, stepPart)
		}
		step = n
	}
	var bits uint64
	for v := lo; v <= hi; v += step {
		bits |= 1 << uint(v)
	}
	return bits, nil
}

func (f field) value(text string) (int, error) {
	if v, ok := f.names[strings.ToLower(text)]; ok && len(text) == 3 {
		return v, nil
	}
	if text == "" || strings.TrimLeft(text, "0123456789") != "" || len(text) > 2 {
		return 0, fmt.Errorf("%w: value %q", ErrNotUnderstood, text)
	}
	v, _ := strconv.Atoi(text)
	if v < f.min || v > f.max {
		return 0, fmt.Errorf("%w: value %q out of range %d-%d", ErrNotUnderstood, text, f.min, f.max)
	}
	return v, nil
}

func has(set uint64, v int) bool { return set&(1<<uint(v)) != 0 }

func (s Schedule) dayMatches(t time.Time) bool {
	dom, dow := has(s.dom, t.Day()), has(s.dow, int(t.Weekday()))
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return dow
	case s.dowStar:
		return dom
	default:
		return dom || dow
	}
}

// Next returns the first instant strictly after `after` whose wall clock in
// loc matches the schedule. A wall time that does not exist that day (the
// gap of a forward daylight-saving change) is skipped: it never produces an
// expected run. A wall time that happens twice (a backward change) is
// expected only at its first occurrence. ok is false when nothing matches
// within searchDays (an impossible date such as 30 February).
func (s Schedule) Next(after time.Time, loc *time.Location) (time.Time, bool) {
	start := after.In(loc)
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	for i := 0; i < searchDays; i++ {
		d := day.AddDate(0, 0, i)
		if !has(s.month, int(d.Month())) || !s.dayMatches(d) {
			continue
		}
		for h := 0; h < 24; h++ {
			if !has(s.hour, h) {
				continue
			}
			for m := 0; m < 60; m++ {
				if !has(s.minute, m) {
					continue
				}
				t, ok := wallTime(d.Year(), d.Month(), d.Day(), h, m, loc)
				if ok && t.After(after) {
					return t, true
				}
			}
		}
	}
	return time.Time{}, false
}

// wallTime resolves a local wall time to its first instant, or reports that
// it does not exist in loc.
func wallTime(y int, mo time.Month, d, h, m int, loc *time.Location) (time.Time, bool) {
	t := time.Date(y, mo, d, h, m, 0, 0, loc)
	if t.Day() != d || t.Hour() != h || t.Minute() != m {
		return time.Time{}, false
	}
	// time.Date does not promise which occurrence of a repeated wall time it
	// returns; step back to the earlier one if there is one.
	for _, back := range []time.Duration{30 * time.Minute, time.Hour} {
		if e := t.Add(-back); e.Day() == d && e.Hour() == h && e.Minute() == m {
			t = e
		}
	}
	return t, true
}
