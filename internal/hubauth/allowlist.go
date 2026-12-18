package hubauth

import (
	"errors"
	"fmt"
	"strings"
)

// Allowlist is the set of OIDC identities permitted to sign in. OIDC proves
// who a person is to the provider; it says nothing about whether this hub
// should let that person in, and an open provider (any Google or GitHub
// account, a multi-tenant directory) authenticates strangers. The allowlist is
// that missing decision, and it is mandatory: an empty one refuses to start.
//
// Two identifiers are supported, both exact matches:
//
//   - Subject (`sub`): stable, never reassigned, scoped to the one issuer the
//     hub is configured with. This is the safe identifier.
//   - Email: friendlier to write, but only as trustworthy as the provider.
//     It matches only when the id_token carries email_verified == true, and
//     it is compared case-insensitively after trimming.
//
// Domains and wildcards are deliberately not supported. A domain entry turns
// the decision into "anyone the provider says has this address", which on a
// multi-tenant provider or one that does not verify addresses is an open door;
// groups and roles are provider-specific claims and are out of scope.
//
// The zero value allows nobody.
type Allowlist struct {
	subjects map[string]struct{}
	emails   map[string]struct{}
}

// NewAllowlist validates and builds an Allowlist. Entries are trimmed; an
// empty entry, a wildcard, or a malformed value is an error rather than being
// skipped, because a typo that silently drops an entry would lock the operator
// out and a typo that silently widens one would let a stranger in.
func NewAllowlist(subjects, emails []string) (Allowlist, error) {
	list := Allowlist{subjects: map[string]struct{}{}, emails: map[string]struct{}{}}
	for _, raw := range subjects {
		subject, err := validateSubject(raw)
		if err != nil {
			return Allowlist{}, err
		}
		list.subjects[subject] = struct{}{}
	}
	for _, raw := range emails {
		email, err := validateEmail(raw)
		if err != nil {
			return Allowlist{}, err
		}
		list.emails[email] = struct{}{}
	}
	return list, nil
}

func validateSubject(raw string) (string, error) {
	subject := strings.TrimSpace(raw)
	switch {
	case subject == "":
		return "", errors.New("empty subject entry")
	case strings.Contains(subject, "*"):
		return "", fmt.Errorf("subject %q: wildcards are not supported", subject)
	case strings.ContainsAny(subject, " \t\r\n"):
		return "", fmt.Errorf("subject %q: must not contain whitespace", subject)
	}
	return subject, nil
}

// plainASCII reports whether s holds only printable ASCII. Anything else is
// refused outright: Unicode case folding makes distinct addresses equal (the
// Kelvin sign U+212A lowercases to "k", U+0130 to "i") and Unicode spaces
// survive or vanish depending on the trimming function.
func plainASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// asciiLower lowercases A-Z only.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func validateEmail(raw string) (string, error) {
	trimmed := strings.Trim(raw, " \t")
	if !plainASCII(trimmed) {
		return "", fmt.Errorf("email %q: only printable ASCII is supported; allowlist internationalised addresses by subject", trimmed)
	}
	email := asciiLower(trimmed)
	switch {
	case email == "":
		return "", errors.New("empty email entry")
	case strings.Contains(email, "*"):
		return "", fmt.Errorf("email %q: wildcards are not supported", email)
	case strings.HasPrefix(email, "@"):
		return "", fmt.Errorf("email %q: domain entries are not supported, list full addresses", email)
	case strings.ContainsAny(email, " \t\r\n,;<>"):
		return "", fmt.Errorf("email %q: malformed address", email)
	}
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || !strings.Contains(domain, ".") {
		return "", fmt.Errorf("email %q: must look like user@example.com", email)
	}
	return email, nil
}

// Empty reports that nobody is allowed.
func (l Allowlist) Empty() bool {
	return len(l.subjects) == 0 && len(l.emails) == 0
}

// Allows decides one identity. It denies by default: a missing subject never
// matches, and an email matches only when the provider verified it.
func (l Allowlist) Allows(subject, email string, emailVerified bool) bool {
	if strings.TrimSpace(subject) != "" {
		if _, ok := l.subjects[subject]; ok {
			return true
		}
	}
	// The claim is never normalised beyond ASCII lowercasing: padding or any
	// non-ASCII character means no match.
	if emailVerified && email != "" && plainASCII(email) && email == strings.Trim(email, " ") {
		if _, ok := l.emails[asciiLower(email)]; ok {
			return true
		}
	}
	return false
}

// splitList splits a comma-separated environment value. It does not drop
// empty items: "a,,b" must reach validation and fail there.
func splitList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return strings.Split(raw, ",")
}
