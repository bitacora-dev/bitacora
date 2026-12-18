package transport

import (
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"strings"
)

// An enrollment code is one string the operator copies as a single value:
//
//	<lookup id>-<secret>
//
// for example "abcdefghijklmnop-abcdefghijklmnopqrstuvwxyzabcdef" (made-up
// characters). Both parts are lowercase base32 without padding, so the alphabet
// is a-z and 2-7: no character that means anything to a shell, none that is
// confused with another when read aloud (0/o, 1/l/i), and the separator '-' is
// not part of the alphabet, which makes the split unambiguous. The whole code
// stays inside what the installer and the panel already accept ([A-Za-z0-9_-]).
//
// The lookup id is not a secret. It is random and independent of the secret, and
// the store keeps it in clear so that presenting a code costs at most one
// Argon2id verification: the id selects the one row to verify, and an id that
// matches no pending row costs none. 80 bits make a collision among pending
// codes negligible (they live 15 minutes and only operators issue them). The
// secret keeps the 160 bits codes always had: far more than brute force needs
// to be hopeless, and the code is pasted rather than typed, so there is no
// usability argument for shortening it. ADR-0014's 32-bit QR pairing code is the
// counter-example: it is short because a person reads it off a screen, and it
// is correspondingly protected by a five-minute TTL and single use. An
// enrollment code grants permanent write capability for a host, so it does not
// get to make that trade. The Argon2id hash covers the whole
// string, id included, so a row whose id was edited in the database no longer
// verifies.
const (
	enrollmentCodeIDBytes     = 10 // 80 bits, 16 base32 characters
	enrollmentCodeSecretBytes = 20 // 160 bits, 32 base32 characters

	enrollmentCodeIDLen     = 16
	enrollmentCodeSecretLen = 32
	enrollmentCodeSeparator = '-'

	// legacyEnrollmentCodeLen is the length of every code issued before lookup
	// ids existed: 20 random bytes as unpadded base64url. Matching it exactly
	// keeps the legacy path from being a way to make the hub scan the legacy
	// rows with arbitrary junk.
	legacyEnrollmentCodeLen = 27

	// MaxEnrollmentCodeLen bounds what is parsed or hashed. The longest code
	// this hub issues is 49 characters and the installer accepts up to 128;
	// anything longer is not a code and is refused before any work is done.
	MaxEnrollmentCodeLen = 128
)

var enrollmentCodeEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewEnrollmentCode returns a fresh code in the identified format.
func NewEnrollmentCode() (string, error) {
	buf := make([]byte, enrollmentCodeIDBytes+enrollmentCodeSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generating enrollment code: %w", err)
	}
	id := enrollmentCodeEncoding.EncodeToString(buf[:enrollmentCodeIDBytes])
	secret := enrollmentCodeEncoding.EncodeToString(buf[enrollmentCodeIDBytes:])
	return strings.ToLower(id) + string(enrollmentCodeSeparator) + strings.ToLower(secret), nil
}

// EnrollmentCodeKind says how a presented string is to be looked up.
type EnrollmentCodeKind int

const (
	// EnrollmentCodeMalformed is not a code in any format this hub accepts:
	// empty, oversized, of a length no code has, or with a character outside
	// [A-Za-z0-9_-]. It is refused without touching the store or an Argon2id
	// slot.
	EnrollmentCodeMalformed EnrollmentCodeKind = iota
	// EnrollmentCodeLegacy is a code in the format used before lookup ids
	// existed (27 characters of base64url). It can only match rows without an
	// id.
	EnrollmentCodeLegacy
	// EnrollmentCodeIdentified carries a lookup id and can only match the row
	// with that id.
	EnrollmentCodeIdentified
)

// ClassifyEnrollmentCode parses a presented code. For EnrollmentCodeIdentified
// it also returns the lookup id.
func ClassifyEnrollmentCode(code string) (EnrollmentCodeKind, string) {
	if code == "" || len(code) > MaxEnrollmentCodeLen {
		return EnrollmentCodeMalformed, ""
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return EnrollmentCodeMalformed, ""
		}
	}
	if id, ok := identifiedParts(code); ok {
		return EnrollmentCodeIdentified, id
	}
	if len(code) == legacyEnrollmentCodeLen {
		return EnrollmentCodeLegacy, ""
	}
	return EnrollmentCodeMalformed, ""
}

// identifiedParts reports whether code has exactly the shape NewEnrollmentCode
// produces, and returns its id.
func identifiedParts(code string) (string, bool) {
	if len(code) != enrollmentCodeIDLen+1+enrollmentCodeSecretLen || code[enrollmentCodeIDLen] != enrollmentCodeSeparator {
		return "", false
	}
	id, secret := code[:enrollmentCodeIDLen], code[enrollmentCodeIDLen+1:]
	if !isBase32Lower(id) || !isBase32Lower(secret) {
		return "", false
	}
	return id, true
}

func isBase32Lower(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z') && !(c >= '2' && c <= '7') {
			return false
		}
	}
	return true
}

// EnrollmentCodeLookupID returns the id of a code in the identified format.
func EnrollmentCodeLookupID(code string) (string, bool) {
	if len(code) > MaxEnrollmentCodeLen {
		return "", false
	}
	return identifiedParts(code)
}

// ErrEnrollmentCodeIDTaken is returned when storing a code whose lookup id is
// already in use. The caller generates another code and tries again.
var ErrEnrollmentCodeIDTaken = fmt.Errorf("enrollment code lookup id already in use")
