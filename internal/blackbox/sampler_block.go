package blackbox

import (
	"bytes"
	"math"
	"path/filepath"
	"sort"
	"strings"
)

// blockCounters is one device's cumulative counters from /proc/diskstats,
// kept from the previous sample to compute an average I/O latency delta.
type blockCounters struct {
	ios             uint64 // reads + writes completed
	weightedIOTicks uint64 // ms, cumulative time spent with I/O outstanding, weighted by queue depth
}

// sampleBlockDevices reads /proc/diskstats. Queue depth (field 12,
// "I/Os currently in progress") is an instantaneous value, read directly;
// average I/O latency has no direct field and is estimated the same way
// iostat does — delta(weighted_io_ticks) / delta(ios) — which needs the
// previous sample, so it's zero on the first one. Devices are limited to
// real disks: loop/dm/md/ram/zram are noise for this purpose, same
// filtering internal/collector/docker and bitacora-smart already apply to
// their own device enumeration.
func (s *Sampler) sampleBlockDevices(out *Sample) {
	raw, err := s.files.read(filepath.Join(s.ProcRoot, "diskstats"))
	if err != nil {
		return
	}

	type row struct {
		name            string
		inProgress      uint32
		ios             uint64
		weightedIOTicks uint64
	}
	var rows []row

	for len(raw) > 0 {
		var line []byte
		line, raw, _ = bytes.Cut(raw, newline)
		// major minor name, then the counters; fields 3, 7, 11 and 13
		// (0-based) are reads completed, writes completed, I/Os in progress
		// and weighted time doing I/O.
		var fields [14][]byte
		rest := line
		n := 0
		for n < len(fields) {
			var field []byte
			if field, rest = nextField(rest); len(field) == 0 {
				break
			}
			fields[n] = field
			n++
		}
		if n < 14 {
			continue
		}
		name := fields[2]
		if isVirtualBlockDevice(string(name)) {
			continue
		}
		rdIOs, ok1 := parseDecimal(fields[3])
		wrIOs, ok2 := parseDecimal(fields[7])
		inProgress, ok3 := parseDecimal(fields[11])
		weightedTicks, ok4 := parseDecimal(fields[13])
		if !ok1 || !ok2 || !ok3 || !ok4 || inProgress > math.MaxUint32 {
			continue
		}
		rows = append(rows, row{
			name:            string(name),
			inProgress:      uint32(inProgress),
			ios:             rdIOs + wrIOs,
			weightedIOTicks: weightedTicks,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })

	cur := make(map[string]blockCounters, len(rows))
	n := 0
	for _, r := range rows {
		if n >= MaxBlockDevices {
			break
		}
		out.BlockQueueDepth[n] = r.inProgress

		cur[r.name] = blockCounters{ios: r.ios, weightedIOTicks: r.weightedIOTicks}
		if prev, ok := s.prevBlock[r.name]; ok && !s.prevAt.IsZero() {
			deltaIOs := deltaUint64(prev.ios, r.ios)
			deltaTicks := deltaUint64(prev.weightedIOTicks, r.weightedIOTicks)
			if deltaIOs > 0 {
				out.BlockLatencyUs[n] = uint32(deltaTicks * 1000 / deltaIOs)
			}
		}
		n++
	}
	out.NumBlockDevices = uint16(n)
	s.prevBlock = cur
}

var virtualBlockPrefixes = []string{"loop", "ram", "sr", "dm-", "md", "zram"}

func isVirtualBlockDevice(name string) bool {
	for _, p := range virtualBlockPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
