package blackbox

var newline = []byte{'\n'}

// nextField returns the first whitespace-separated field of b and what
// follows it. Both are subslices of b: nothing is allocated, which is the
// point, since the sampler parses several procfs files every second.
func nextField(b []byte) (field, rest []byte) {
	i := 0
	for i < len(b) && isSpace(b[i]) {
		i++
	}
	j := i
	for j < len(b) && !isSpace(b[j]) {
		j++
	}
	return b[i:j], b[j:]
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

// parseDecimal parses an unsigned base-10 integer that fills all of b. It
// is strconv.ParseUint(string(b), 10, 64) without the allocations: no
// string conversion and no *NumError for the non-numeric fields the
// sampler meets on purpose (an IRQ description, a trailing label).
func parseDecimal(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var n uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if n > (^uint64(0)-d)/10 {
			return 0, false // overflow
		}
		n = n*10 + d
	}
	return n, true
}
