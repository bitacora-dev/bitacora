package cpuconsumers

import (
	"slices"
	"sort"
)

// maxListed is how many subdirectory names listDirs keeps per directory:
// one more than maxCgroups, so the caller can tell the cap was reached and
// mark the snapshot truncated (ADR-0033 section 3).
const maxListed = maxCgroups + 1

// keepName adds name to names, which stays sorted and at most limit long.
// Once it is full, a name that sorts after the last one kept is skipped
// without allocating, and any other replaces the last one. The result is
// the limit smallest names in name order, whatever order the directory
// returned them in, so the listing is bounded and the walk still reads
// "by order of name" as ADR-0033 section 3 requires.
func keepName(names []string, name []byte, limit int) []string {
	if len(names) >= limit && string(name) >= names[len(names)-1] {
		return names
	}
	i := sort.Search(len(names), func(i int) bool { return names[i] >= string(name) })
	if i < len(names) && names[i] == string(name) {
		return names
	}
	if len(names) >= limit {
		names = names[:limit-1]
	}
	return slices.Insert(names, i, string(name))
}
