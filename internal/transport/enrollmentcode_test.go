package transport

import (
	"strings"
	"testing"
)

func TestNewEnrollmentCodeHasTheDocumentedShape(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		code, err := NewEnrollmentCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != 49 || code[16] != '-' {
			t.Fatalf("code %q: want 16 + '-' + 32 characters", code)
		}
		kind, id := ClassifyEnrollmentCode(code)
		if kind != EnrollmentCodeIdentified || id != code[:16] {
			t.Fatalf("code %q classified as %v / %q", code, kind, id)
		}
		if strings.ContainsAny(code[:16]+code[17:], "-_01 89ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			t.Fatalf("code %q has a character outside [a-z2-7]", code)
		}
		if seen[code] {
			t.Fatalf("duplicate code %q", code)
		}
		seen[code] = true
	}
}

func TestClassifyEnrollmentCode(t *testing.T) {
	id := strings.Repeat("a", 16)
	secret := strings.Repeat("b", 32)
	cases := []struct {
		name string
		code string
		want EnrollmentCodeKind
	}{
		{"empty", "", EnrollmentCodeMalformed},
		{"oversized", strings.Repeat("a", MaxEnrollmentCodeLen+1), EnrollmentCodeMalformed},
		{"wrong alphabet", "abc def", EnrollmentCodeMalformed},
		{"dot", id + "." + secret, EnrollmentCodeMalformed},
		{"non-ascii", "abcé-xyz", EnrollmentCodeMalformed},
		{"identified", id + "-" + secret, EnrollmentCodeIdentified},
		{"underscore as separator", id + "_" + secret, EnrollmentCodeMalformed},
		{"legacy base64url", "Xy_9-AbCdEfGhIjKlMnOpQrStUv", EnrollmentCodeLegacy},
		{"only id", id, EnrollmentCodeMalformed},
		{"id and separator", id + "-", EnrollmentCodeMalformed},
		{"only separator", "-", EnrollmentCodeMalformed},
		{"short secret", id + "-" + secret[:31], EnrollmentCodeMalformed},
		{"long secret", id + "-" + secret + "a", EnrollmentCodeMalformed},
		{"uppercase in secret", id + "-" + strings.Repeat("B", 32), EnrollmentCodeMalformed},
		{"digit 1 outside base32", id + "-" + strings.Repeat("1", 32), EnrollmentCodeMalformed},
		{"legacy length 26", "Xy_9-AbCdEfGhIjKlMnOpQrSt", EnrollmentCodeMalformed},
	}
	for _, c := range cases {
		if got, _ := ClassifyEnrollmentCode(c.code); got != c.want {
			t.Errorf("%s: kind = %v, want %v", c.name, got, c.want)
		}
	}
}

// The id selects a row and is public; the secret authorizes. They must come
// from independent random bytes, and the secret must carry its full entropy.
func TestEnrollmentCodePartsAreIndependentAndFullyRandom(t *testing.T) {
	const n = 2000
	ids, secrets := map[string]bool{}, map[string]bool{}
	tails := map[byte]int{}
	for range n {
		code, err := NewEnrollmentCode()
		if err != nil {
			t.Fatal(err)
		}
		id, secret := code[:16], code[17:]
		if secret[:16] == id || secret[16:] == id {
			t.Fatalf("the secret of %q repeats the id", code)
		}
		ids[id], secrets[secret] = true, true
		tails[secret[len(secret)-1]]++
		// 10 random bytes padded with zeros would end in a constant run of 'a'.
		if strings.HasSuffix(secret, strings.Repeat("a", 8)) {
			t.Fatalf("the secret of %q has a constant tail", code)
		}
	}
	if len(ids) != n || len(secrets) != n {
		t.Fatalf("%d distinct ids and %d distinct secrets among %d codes, want all distinct", len(ids), len(secrets), n)
	}
	// The last base32 character of 160 bits carries all 5 bits: with 2000
	// samples every one of the 32 values shows up.
	if len(tails) != 32 {
		t.Fatalf("the secret's last character took %d distinct values, want 32", len(tails))
	}
}
