package unraiduserscripts

import (
	"errors"
	"io"
	"strings"
)

// Safety caps of the header read (ADR-0034 section 1). Reaching either
// before the header ends makes the header "not readable" for that entry.
const (
	headerMaxLines = 64
	headerMaxBytes = 8 << 10
)

// header is what is kept from a script's "#key=value" header: exactly the
// five keys of ADR-0034 section 1. ok is false when the safety cap was
// reached before the header ended.
type header struct {
	name, description                      string
	foregroundOnly, arrayStarted, noParity bool
	ok                                     bool
}

// phpSpace is the set PHP's trim() strips, minus the line breaks the reader
// handles itself.
func phpSpace(b byte) bool { return b == ' ' || b == '\t' || b == 0 || b == '\x0b' }

const phpTrimSet = " \t\n\r\x00\x0b"

// line classes while a line is being read.
const (
	lineStart = iota // nothing but carriage returns seen yet
	lineHash         // starts with '#': a header candidate, kept whole
	lineLess         // starts with '<': a "<?" line if the next byte is '?'
	lineSkip         // a "<?" line: skipped, its bytes are not kept
	lineBlank        // only blanks so far
)

// readHeader reads a script's header exactly as the plugin's getRawVariables
// interprets it (pkg:helpers.php:24-57, as ADR-0034 "Contexto" describes it):
// carriage returns are ignored; lines starting with "#!", blank lines and
// lines starting with "<?" are skipped; a line starting with '#' without '='
// is skipped; a '#' line with '=' loses every '#', is trimmed and loses every
// '(' and ')'; any other line ends the header. The key is the trimmed text
// before the first '=', the value the untrimmed text between the first and
// the second '='; the last occurrence of a key wins.
//
// It reads one byte per Read call, so no buffer ever holds bytes ahead of
// what has been classified, and it stops at the first byte that proves a
// line is not part of the header: of the script body, at most that single
// byte is read, and it is discarded. r is never read past that point.
func readHeader(r io.Reader) (header, error) {
	h := header{}
	var one [1]byte
	var line []byte
	class, total, lines := lineStart, 0, 0
	for {
		n, err := r.Read(one[:])
		if n == 0 {
			if errors.Is(err, io.EOF) {
				if class == lineHash {
					h.apply(line)
				}
				return h.done(), nil
			}
			if err != nil {
				return header{}, err
			}
			continue
		}
		total++
		if total > headerMaxBytes {
			return header{}, nil
		}
		b := one[0]
		if b == '\r' {
			continue
		}
		if b == '\n' {
			switch class {
			case lineLess:
				return h.done(), nil // "<" alone is not "<?": it ends the header
			case lineHash:
				h.apply(line)
			}
			line, class = line[:0], lineStart
			lines++
			if lines >= headerMaxLines {
				return header{}, nil
			}
			continue
		}
		switch class {
		case lineStart:
			switch {
			case b == '#':
				class = lineHash
				line = append(line, b)
			case b == '<':
				class = lineLess
			case phpSpace(b):
				class = lineBlank
			default:
				return h.done(), nil
			}
		case lineLess:
			if b != '?' {
				return h.done(), nil
			}
			class = lineSkip
		case lineBlank:
			if !phpSpace(b) {
				// Not blank, and it does not start with '#' or "<?".
				return h.done(), nil
			}
		case lineHash:
			line = append(line, b)
		}
	}
}

func (h header) done() header {
	h.ok = true
	return h
}

// parensRemover drops the brackets PHP's getRawVariables strips; built once,
// since a strings.Replacer builds its tables on first use.
var parensRemover = strings.NewReplacer("(", "", ")", "")

// apply processes one complete line that starts with '#'.
func (h *header) apply(raw []byte) {
	s := string(raw)
	if strings.HasPrefix(s, "#!") || !strings.Contains(s, "=") {
		return
	}
	s = strings.ReplaceAll(s, "#", "")
	s = strings.Trim(s, phpTrimSet)
	s = parensRemover.Replace(s)
	parts := strings.SplitN(s, "=", 3)
	if len(parts) < 2 {
		return
	}
	key, value := strings.Trim(parts[0], phpTrimSet), parts[1]
	switch key {
	case "name":
		h.name = value
	case "description":
		h.description = value
	case "foregroundOnly":
		h.foregroundOnly = phpBool(value)
	case "arrayStarted":
		h.arrayStarted = phpBool(value)
	case "noParity":
		h.noParity = phpBool(value)
	}
	// Any other key (argumentDefault, argumentDescription, clearLog...) is
	// dropped here, as it is read.
}

// phpBool follows FILTER_VALIDATE_BOOLEAN (pkg:helpers.php:66): "1", "true",
// "on" and "yes", case-insensitive and trimmed, are true; anything else is
// false.
func phpBool(v string) bool {
	switch strings.ToLower(strings.Trim(v, phpTrimSet)) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}
