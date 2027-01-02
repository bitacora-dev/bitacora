package cronexpr

import (
	"errors"
	"testing"
	"time"
	_ "time/tzdata" // DST cases must not depend on the runner's zoneinfo
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("loading %s: %v", name, err)
	}
	return loc
}

// The five-field forms the owner's Unraid host uses (ADR-0034, facts of
// 2026-12-31) plus the list, range, step and name forms the ADR admits.
func TestParse_Understood(t *testing.T) {
	for _, expr := range []string{
		"0 15,21 * * *",
		"0 16,22 * * 1-5",
		"0 2 * * *",
		"30 6 * * *",
		"*/15 * * * *",
		"0 0-12/3 * * *",
		"0 4 1 jan,JUL *",
		"0 4 * * mon-fri",
		"5 4 * * sun",
		"0 0 1,15 * 1",
		"  0   2  *  *  *  ",
		"0 0 *,5 * *", // a leading-star day field beside an exact star is unambiguous
		"0 0 * * */2",
		"0 0 */2 * *",
		"0\t2\t*\t*\t*",
	} {
		if _, err := Parse(expr); err != nil {
			t.Errorf("Parse(%q) = %v, want understood", expr, err)
		}
	}
}

// Anything outside the ADR's list is "not understood", never a guess.
func TestParse_NotUnderstood(t *testing.T) {
	for _, expr := range []string{
		"",
		"@daily",
		"@reboot",
		"0 2 * *",             // four fields
		"0 2 * * * /bin/true", // six fields: a crontab line, not an expression
		"0 0 2 * * *",         // seconds field
		"60 * * * *",          // out of range
		"* 24 * * *",
		"* * 0 * *",
		"* * 32 * *",
		"* * * 13 *",
		"* * * * 7", // Sunday as 7 is implementation-dependent
		"* * * * 8",
		"5-1 * * * *",  // reversed range
		"*/0 * * * *",  // zero step
		"5/10 * * * *", // a step on a single value is implementation-dependent
		"1,,2 * * * *",
		"* * L * *",
		"* * 15W * *",
		"* * * * 1#2",
		"* * ? * *",
		"H * * * *",
		"* * * january *",
		"* * * * monday",
		"-1 * * * *",
		"0 0 */2 * 1", // star-with-step beside a restricted field: OR or AND depends on the cron
		"0 0 1 * */2",
		// Any day field that starts with "*" but is not exactly "*", beside a
		// restricted one: vixie and dcron treat the leading "*" as a star and
		// AND the day fields, the classic rule ORs them (review of PR #206, S3).
		"0 0 *,5 * 1",
		"0 0 15 * *,1",
		"0 0 */2,5 * mon",
		"0 0 *,1 * *,2",
	} {
		if _, err := Parse(expr); !errors.Is(err, ErrNotUnderstood) {
			t.Errorf("Parse(%q) = %v, want ErrNotUnderstood", expr, err)
		}
	}
}

func TestNext(t *testing.T) {
	utc := time.UTC
	madrid := mustLoc(t, "Europe/Madrid")
	cases := []struct {
		name  string
		expr  string
		after time.Time
		loc   *time.Location
		want  time.Time
	}{
		{"same day later slot", "0 15,21 * * *", time.Date(2026, 12, 31, 15, 0, 1, 0, utc), utc, time.Date(2026, 12, 31, 21, 0, 0, 0, utc)},
		{"next day first slot", "0 15,21 * * *", time.Date(2026, 12, 31, 21, 0, 0, 0, utc), utc, time.Date(2027, 1, 1, 15, 0, 0, 0, utc)},
		{"strictly after", "0 2 * * *", time.Date(2027, 1, 1, 2, 0, 0, 0, utc), utc, time.Date(2027, 1, 2, 2, 0, 0, 0, utc)},
		{"weekday range skips the weekend", "0 16,22 * * 1-5", time.Date(2027, 1, 1, 22, 30, 0, 0, utc), utc, time.Date(2027, 1, 4, 16, 0, 0, 0, utc)}, // Fri -> Mon
		{"names", "0 4 * * sat", time.Date(2027, 1, 1, 0, 0, 0, 0, utc), utc, time.Date(2027, 1, 2, 4, 0, 0, 0, utc)},
		{"month names", "0 4 1 jul *", time.Date(2027, 1, 1, 0, 0, 0, 0, utc), utc, time.Date(2027, 7, 1, 4, 0, 0, 0, utc)},
		{"step", "*/15 * * * *", time.Date(2027, 1, 1, 10, 7, 30, 0, utc), utc, time.Date(2027, 1, 1, 10, 15, 0, 0, utc)},
		{"range with step", "0 0-12/6 * * *", time.Date(2027, 1, 1, 6, 0, 0, 0, utc), utc, time.Date(2027, 1, 1, 12, 0, 0, 0, utc)},
		{"leap day", "0 0 29 2 *", time.Date(2027, 1, 1, 0, 0, 0, 0, utc), utc, time.Date(2028, 2, 29, 0, 0, 0, 0, utc)},
		// Both day fields restricted: either matches (the classic cron rule).
		{"day of month or day of week", "0 0 15 * 1", time.Date(2027, 1, 5, 0, 0, 0, 0, utc), utc, time.Date(2027, 1, 11, 0, 0, 0, 0, utc)},
		{"evaluated in the host zone", "30 6 * * *", time.Date(2027, 1, 1, 6, 0, 0, 0, utc), madrid, time.Date(2027, 1, 2, 6, 30, 0, 0, madrid)},
		// Spring forward (Madrid, 2027-03-28 02:00 -> 03:00): 02:30 does not
		// exist that day, so no run is expected then; the next one is the
		// following day's. Skipping can delay an overdue notice, never invent one.
		{"time inside the spring gap is skipped", "30 2 * * *", time.Date(2027, 3, 27, 12, 0, 0, 0, madrid), madrid, time.Date(2027, 3, 29, 2, 30, 0, 0, madrid)},
		// Fall back (Madrid, 2027-10-31 03:00 -> 02:00): 02:30 happens twice;
		// only the first occurrence is expected, and once it is past the
		// next one is the following day's, never the repeated hour.
		{"repeated hour: first occurrence", "30 2 * * *", time.Date(2027, 10, 30, 12, 0, 0, 0, madrid), madrid, time.Date(2027, 10, 31, 0, 30, 0, 0, utc)},
		{"repeated hour: second occurrence is not expected", "30 2 * * *", time.Date(2027, 10, 31, 0, 31, 0, 0, utc), madrid, time.Date(2027, 11, 1, 2, 30, 0, 0, madrid)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Parse(tc.expr)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.expr, err)
			}
			got, ok := s.Next(tc.after, tc.loc)
			if !ok {
				t.Fatalf("Next(%s) found nothing", tc.after)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("Next(%s) = %s, want %s", tc.after, got.UTC(), tc.want.UTC())
			}
		})
	}
}

// An expression that parses but never fires (30 February) has no next run:
// the caller must report it as not understood rather than invent a date.
func TestNext_NeverFires(t *testing.T) {
	s, err := Parse("0 0 30 2 *")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := s.Next(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC); ok {
		t.Fatalf("Next = %s, want none", got)
	}
}
