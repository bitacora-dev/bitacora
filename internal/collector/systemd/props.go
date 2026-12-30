package systemd

import (
	"encoding/hex"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Origin of a unit, derived from where its unit file lives (ADR-0031): what
// the operator installed versus what the distribution ships. The hub uses it
// to decide what is visible by default; the agent publishes every unit.
const (
	OriginOperator = "operator"
	OriginVendor   = "vendor"
	OriginOther    = "other"
)

// unitOrigin classifies a FragmentPath. Only files directly under the
// canonical directories count; anything else — /run, generated units,
// transient units with no file at all — is "other".
func unitOrigin(fragmentPath string) string {
	switch {
	case strings.HasPrefix(fragmentPath, "/etc/systemd/system/"):
		return OriginOperator
	case strings.HasPrefix(fragmentPath, "/usr/lib/systemd/system/"),
		strings.HasPrefix(fragmentPath, "/lib/systemd/system/"):
		return OriginVendor
	default:
		return OriginOther
	}
}

// Bounds, in characters, for free-form strings that end up stored by the hub.
// Far above anything systemd produces in practice; they exist so a hostile
// or broken unit file cannot make one inventory row arbitrarily large.
const (
	maxDescriptionLen = 256
	maxPathLen        = 512
	maxSpecLen        = 512
	maxStateLen       = 64
)

// cleanDescription makes a unit's Description safe to store and display as
// one line of plain text. It drops:
//   - C0/C1 control characters (unicode.IsControl: NUL, ESC, CR, LF, NEL...),
//     so no terminal escape sequence or line break reaches a consumer;
//   - U+2028 LINE SEPARATOR and U+2029 PARAGRAPH SEPARATOR, which are not
//     controls (categories Zl/Zp) but break lines in browsers and editors
//     exactly like LF;
//   - bidirectional formatting characters (unicode.Bidi_Control: embeddings,
//     overrides, isolates and the LRM/RLM/ALM marks), which are not controls
//     either (category Cf) but can make the displayed text read differently
//     from the stored one. A systemd description has no legitimate need for
//     them: right-to-left text still renders by the default algorithm.
//
// Invalid UTF-8 cannot come from D-Bus (the wire format requires valid
// strings), but if it did each bad byte becomes U+FFFD rather than being
// passed through. Everything else, including non-ASCII letters, is kept.
func cleanDescription(s string) string {
	return truncate(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control) {
			return -1
		}
		return r
	}, s), maxDescriptionLen)
}

func truncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}

// unitProps is what the collector keeps from org.freedesktop.systemd1.Unit.
// The full property map (about a hundred entries) is parsed and dropped
// immediately; only these fields stay in memory between cycles (ADR-0024).
type unitProps struct {
	FragmentPath  string
	UnitFileState string
	InvocationID  string
	InactiveExit  uint64 // InactiveExitTimestamp: when the current/last invocation started
	InactiveEnter uint64 // InactiveEnterTimestamp: when the unit last became inactive or failed
}

// timerProps is what the collector keeps from org.freedesktop.systemd1.Timer.
type timerProps struct {
	Triggers    string // the unit the timer activates
	Calendar    string
	Monotonic   string
	LastTrigger uint64 // LastTriggerUSec, realtime µs
	NextElapse  uint64 // NextElapseUSecRealtime, realtime µs
	Persistent  bool
}

// serviceProps is what the collector keeps from org.freedesktop.systemd1.Service.
type serviceProps struct {
	Type          string
	Result        string
	ExecMainStart uint64 // realtime µs
	ExecMainExit  uint64 // realtime µs
	ExecMainCode  int32  // CLD_* from waitid(2)
	ExecMainState int32  // ExecMainStatus: exit status or signal number, per ExecMainCode
	ControlGroup  string
}

func parseUnitProps(m map[string]any) unitProps {
	return unitProps{
		FragmentPath:  truncate(asString(m["FragmentPath"]), maxPathLen),
		UnitFileState: truncate(asString(m["UnitFileState"]), maxStateLen),
		InvocationID:  invocationID(m["InvocationID"]),
		InactiveExit:  asUint64(m["InactiveExitTimestamp"]),
		InactiveEnter: asUint64(m["InactiveEnterTimestamp"]),
	}
}

func parseTimerProps(m map[string]any) timerProps {
	return timerProps{
		Triggers:    truncate(asString(m["Unit"]), maxPathLen),
		Calendar:    truncate(calendarSpec(m["TimersCalendar"]), maxSpecLen),
		Monotonic:   truncate(monotonicSpec(m["TimersMonotonic"]), maxSpecLen),
		LastTrigger: asUint64(m["LastTriggerUSec"]),
		NextElapse:  asUint64(m["NextElapseUSecRealtime"]),
		Persistent:  asBool(m["Persistent"]),
	}
}

func parseServiceProps(m map[string]any) serviceProps {
	return serviceProps{
		Type:          truncate(asString(m["Type"]), maxStateLen),
		Result:        truncate(asString(m["Result"]), maxStateLen),
		ExecMainStart: asUint64(m["ExecMainStartTimestamp"]),
		ExecMainExit:  asUint64(m["ExecMainExitTimestamp"]),
		ExecMainCode:  asInt32(m["ExecMainCode"]),
		ExecMainState: asInt32(m["ExecMainStatus"]),
		ControlGroup:  truncate(asString(m["ControlGroup"]), maxPathLen),
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func asUint64(v any) uint64 {
	switch n := v.(type) {
	case uint64:
		return n
	case uint32:
		return uint64(n)
	case int64:
		if n > 0 {
			return uint64(n)
		}
	}
	return 0
}

func asInt32(v any) int32 {
	switch n := v.(type) {
	case int32:
		return n
	case int64:
		return int32(n)
	case uint32:
		return int32(n)
	}
	return 0
}

// invocationID renders systemd's 128-bit invocation ID (type "ay") the way
// systemctl and the journal show it: 32 lowercase hex digits. Anything other
// than exactly 16 bytes — including the all-zero "no invocation yet" value —
// is reported as empty.
func invocationID(v any) string {
	b, ok := v.([]byte)
	if !ok || len(b) != 16 {
		return ""
	}
	for _, x := range b {
		if x != 0 {
			return hex.EncodeToString(b)
		}
	}
	return ""
}

// calendarSpec renders TimersCalendar, a(sst) = (base, spec, next), as
// "OnCalendar=<spec>" entries joined by "; ".
func calendarSpec(v any) string {
	var parts []string
	for _, entry := range asTuples(v) {
		if len(entry) < 2 {
			continue
		}
		base, _ := entry[0].(string)
		spec, _ := entry[1].(string)
		if base == "" || spec == "" {
			continue
		}
		parts = append(parts, base+"="+spec)
	}
	return strings.Join(parts, "; ")
}

// monotonicSpec renders TimersMonotonic, a(stt) = (base, µs, next), as
// "OnUnitActiveUSec=24h0m0s" entries joined by "; ". The base keeps
// systemd's own property name so nothing is lost in translation.
func monotonicSpec(v any) string {
	var parts []string
	for _, entry := range asTuples(v) {
		if len(entry) < 2 {
			continue
		}
		base, _ := entry[0].(string)
		if base == "" {
			continue
		}
		parts = append(parts, base+"="+(time.Duration(asUint64(entry[1]))*time.Microsecond).String())
	}
	return strings.Join(parts, "; ")
}

// asTuples accepts the shapes godbus decodes an array of structs into when it
// arrives inside a variant ([][]any), plus []any of []any.
func asTuples(v any) [][]any {
	switch t := v.(type) {
	case [][]any:
		return t
	case []any:
		out := make([][]any, 0, len(t))
		for _, e := range t {
			if tuple, ok := e.([]any); ok {
				out = append(out, tuple)
			}
		}
		return out
	}
	return nil
}

// usecTime converts a systemd realtime µs timestamp. Zero and systemd's
// USEC_INFINITY sentinel mean no known timestamp.
func usecTime(us uint64) time.Time {
	if us == 0 || us == ^uint64(0) {
		return time.Time{}
	}
	return time.UnixMicro(int64(us)).UTC()
}

// formatUsec renders a realtime µs timestamp as RFC 3339 (UTC), the format
// the other inventory kinds use for instants; empty when it never happened.
func formatUsec(us uint64) string {
	t := usecTime(us)
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

func formatInt(n int32) string { return strconv.FormatInt(int64(n), 10) }

func formatBool(b bool) string { return strconv.FormatBool(b) }
