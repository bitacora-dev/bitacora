package blackbox

import (
	"bytes"
	"path/filepath"
	"slices"
)

// sampleCPU fills NumCPUs/CPUBusyPct from /proc/stat, the same delta-based
// busy ratio as internal/collector/cpu — reimplemented here rather than
// imported because that package's Collector is wired to collector.Sink
// (ADR-0007's runtime), and the black box is deliberately the one
// exception to that path (ADR-0011: "camino de código separado del
// runtime de collectors [...] debe sobrevivir a un agente degradado").
//
// It also sets s.cpuIDs — the sorted list of logical CPU IDs /proc/stat
// currently reports — which every other per-CPU metric (frequency,
// throttling, interrupts) indexes by, so index i always means the same
// logical CPU across every array in the resulting Sample.
func (s *Sampler) sampleCPU(out *Sample) {
	raw, err := s.files.read(filepath.Join(s.ProcRoot, "stat"))
	if err != nil {
		return
	}
	cur := s.curCPU
	if cur == nil {
		cur = make(map[int64]cpuStat)
	}
	clear(cur)
	running, blocked, ok := parseProcStat(raw, cur)
	if !ok {
		s.curCPU = cur
		return
	}
	out.ProcsRunnable = running
	out.ProcsBlockedD = blocked

	ids := s.cpuIDs[:0]
	for id := range cur {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if len(ids) > MaxCPUs {
		ids = ids[:MaxCPUs]
	}
	s.cpuIDs = ids
	out.NumCPUs = uint16(len(ids))

	if s.prevCPU != nil && !s.prevAt.IsZero() {
		for i, id := range ids {
			prev, ok := s.prevCPU[id]
			if !ok {
				continue // a CPU that came online since the last sample
			}
			if ratio, ok := cpuBusyRatio(prev, cur[id]); ok {
				out.CPUBusyPct[i] = float32(ratio * 100)
			}
		}
	}

	s.prevCPU, s.curCPU = cur, s.prevCPU
}

// cpuStat is one logical CPU's line of /proc/stat, in seconds: the fields
// and the unit of procfs.CPUStat, which the sampler used to parse the file
// with. Only the fields the busy ratio needs are kept.
type cpuStat struct {
	User, Nice, System, Idle, Iowait, IRQ, SoftIRQ, Steal float64
}

// userHZ is the USER_HZ tick /proc/stat counts in; procfs divides by the
// same constant, so the ratios below are computed from identical values.
const userHZ = 100

// parseProcStat reads the per-CPU lines ("cpuN user nice system idle iowait
// irq softirq steal ...") and the procs_running / procs_blocked counters of
// /proc/stat into cpus, without allocating per line. The aggregate "cpu"
// line is skipped, as procfs did. Missing trailing fields are zero, as with
// procfs; a line whose CPU number does not parse is skipped. ok is false
// when no CPU line is present at all.
func parseProcStat(raw []byte, cpus map[int64]cpuStat) (running, blocked uint32, ok bool) {
	for len(raw) > 0 {
		var line []byte
		line, raw, _ = bytes.Cut(raw, newline)
		label, rest := nextField(line)
		switch {
		case len(label) > 3 && string(label[:3]) == "cpu":
			id, ok := parseDecimal(label[3:])
			if !ok {
				continue
			}
			var v [8]float64
			for i := range v {
				var field []byte
				field, rest = nextField(rest)
				n, ok := parseDecimal(field)
				if !ok {
					break
				}
				v[i] = float64(n) / userHZ
			}
			cpus[int64(id)] = cpuStat{User: v[0], Nice: v[1], System: v[2], Idle: v[3], Iowait: v[4], IRQ: v[5], SoftIRQ: v[6], Steal: v[7]}
		case string(label) == "procs_running":
			field, _ := nextField(rest)
			n, _ := parseDecimal(field)
			running = uint32(n)
		case string(label) == "procs_blocked":
			field, _ := nextField(rest)
			n, _ := parseDecimal(field)
			blocked = uint32(n)
		}
	}
	return running, blocked, len(cpus) > 0
}

func cpuBusyRatio(prev, cur cpuStat) (float64, bool) {
	prevTotal := cpuStatTotal(prev)
	curTotal := cpuStatTotal(cur)
	deltaTotal := curTotal - prevTotal
	if deltaTotal <= 0 {
		return 0, false
	}
	deltaIdle := (cur.Idle + cur.Iowait) - (prev.Idle + prev.Iowait)
	busy := deltaTotal - deltaIdle
	if busy < 0 {
		busy = 0
	}
	return busy / deltaTotal, true
}

func cpuStatTotal(c cpuStat) float64 {
	return c.User + c.Nice + c.System + c.Idle + c.Iowait + c.IRQ + c.SoftIRQ + c.Steal
}
