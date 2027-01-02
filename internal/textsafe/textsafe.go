// Package textsafe makes untrusted free text safe to store and display as one
// line of plain text. It is the cleanDescription rule ADR-0031 wrote for
// systemd unit descriptions, moved here with the limit as a parameter so the
// Unraid User Scripts source applies exactly the same rule (ADR-0034 section
// 3) without a second copy.
package textsafe

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// OneLine drops, then truncates to maxRunes runes (never bytes):
//   - C0/C1 control characters (unicode.IsControl: NUL, ESC, CR, LF, NEL...),
//     so no terminal escape sequence or line break reaches a consumer;
//   - U+2028 LINE SEPARATOR and U+2029 PARAGRAPH SEPARATOR, which are not
//     controls (categories Zl/Zp) but break lines in browsers and editors
//     exactly like LF;
//   - bidirectional formatting characters (unicode.Bidi_Control: embeddings,
//     overrides, isolates and the LRM/RLM/ALM marks), which are not controls
//     either (category Cf) but can make the displayed text read differently
//     from the stored one.
//
// Each invalid UTF-8 byte becomes U+FFFD rather than being passed through.
// Everything else, including non-ASCII letters and markup, is kept as text:
// the result is for display only and is never interpreted.
func OneLine(s string, maxRunes int) string {
	return Truncate(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control) {
			return -1
		}
		return r
	}, s), maxRunes)
}

// Truncate keeps at most limit runes of s.
func Truncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}
