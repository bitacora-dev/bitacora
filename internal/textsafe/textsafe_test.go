package textsafe

import (
	"strings"
	"testing"
)

func TestOneLine(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "Copies the photos", "Copies the photos"},
		{"controls dropped", "a\x00b\x1b[31mc\r\nd\u0085e", "ab[31mcde"},
		{"line and paragraph separators dropped", "a\u2028b\u2029c", "abc"},
		{"bidi controls dropped", "a\u202eb\u2066c\u200fd", "abcd"},
		{"non-ASCII kept", "Copia de fotos — ñandú", "Copia de fotos — ñandú"},
		{"invalid UTF-8 becomes U+FFFD", "a\xffb", "a\ufffdb"},
		{"HTML is text", "<b>x</b><br>", "<b>x</b><br>"},
	}
	for _, tc := range cases {
		if got := OneLine(tc.in, 256); got != tc.want {
			t.Errorf("%s: OneLine(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestOneLine_TruncatesByRunes(t *testing.T) {
	in := strings.Repeat("ñ", 300)
	got := OneLine(in, 128)
	if n := len([]rune(got)); n != 128 {
		t.Fatalf("got %d runes, want 128", n)
	}
	if got != strings.Repeat("ñ", 128) {
		t.Fatal("truncation split a rune")
	}
}

func TestTruncate(t *testing.T) {
	if got := Truncate("abcdef", 3); got != "abc" {
		t.Fatalf("Truncate = %q", got)
	}
	if got := Truncate("ab", 3); got != "ab" {
		t.Fatalf("Truncate = %q", got)
	}
}
