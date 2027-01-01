package cpuconsumers

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

// sanitizeID cleans a cgroup path before it leaves the host. The path is
// untrusted input (ADR-0005): whoever creates a unit or a cgroup picks its
// name. Removed: C0 and C1 control characters, DEL, invalid UTF-8, and
// whole terminal escape sequences (CSI "ESC [ ... final", OSC "ESC ] ...
// BEL or ST", and any other "ESC x" pair), so nothing reaching a terminal
// or a log can move the cursor, clear the screen or retitle a window.
// systemd's own \xNN escapes are plain printable text and stay exactly as
// on disk (ADR-0033 section 2).
//
// The result is at most maxIDBytes. A longer clean path keeps its first
// bytes, cut on a rune boundary, plus "~" and 16 hex digits of the SHA-256
// of the original path, so two long paths sharing their first 255 bytes
// stay two ids instead of collapsing into one row.
func sanitizeID(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size <= 1:
			i++
			continue
		case r == 0x1b:
			i = skipEscape(s, i+1)
			continue
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			i += size
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	clean := b.String()
	if len(clean) <= maxIDBytes {
		return clean
	}
	sum := sha256.Sum256([]byte(s))
	suffix := "~" + hex.EncodeToString(sum[:idHashBytes])
	cut := maxIDBytes - len(suffix)
	for cut > 0 && !utf8.RuneStart(clean[cut]) {
		cut--
	}
	return clean[:cut] + suffix
}

// idHashBytes is how much of the SHA-256 a cut id keeps: 8 bytes, 16 hex
// digits, enough that two cgroups under the same 238-byte prefix do not
// collide by chance.
const idHashBytes = 8

// skipEscape returns the index just past the escape sequence whose ESC was
// at i-1.
func skipEscape(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[': // CSI: parameters and intermediates, then a final byte 0x40-0x7e
		for i++; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return i
	case ']', 'P', '_', '^', 'X': // OSC/DCS/APC/PM/SOS: up to BEL or ST (ESC \)
		for i++; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return i
	default: // a two-byte escape
		return i + 1
	}
}
