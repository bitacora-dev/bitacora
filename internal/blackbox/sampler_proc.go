package blackbox

import (
	"bytes"
	"path/filepath"
	"strconv"
)

// sampleMemory fills the memory fields from /proc/meminfo, via procfs
// (already a project dependency — internal/collector/memory reads it the
// same way).
func (s *Sampler) sampleMemory(out *Sample) {
	mi, err := s.fs.Meminfo()
	if err != nil {
		return
	}
	if mi.MemTotal != nil {
		out.MemTotalKB = *mi.MemTotal
	}
	if mi.MemAvailable != nil {
		out.MemAvailableKB = *mi.MemAvailable
	}
	if mi.Cached != nil {
		out.MemCachedKB = *mi.Cached
	}
	if mi.Dirty != nil {
		out.MemDirtyKB = *mi.Dirty
	}
	if mi.Writeback != nil {
		out.MemWritebackKB = *mi.Writeback
	}
	if mi.SwapTotal != nil && mi.SwapFree != nil && *mi.SwapTotal >= *mi.SwapFree {
		out.MemSwapUsedKB = *mi.SwapTotal - *mi.SwapFree
	}
}

// sampleLoad fills LoadAvg1 from /proc/loadavg. The CPU sample also
// fills process counts from the same /proc/stat snapshot.
func (s *Sampler) sampleLoad(out *Sample) {
	if la, err := s.fs.LoadAvg(); err == nil {
		out.LoadAvg1 = float32(la.Load1)
	}
}

// sampleInterrupts parses /proc/interrupts and sums, per logical CPU, the
// interrupt count across every IRQ line — ADR-0011 wants "interrupciones
// por CPU", not a full per-line breakdown, which would blow well past the
// "leer barato" budget. Reports the delta since the previous sample,
// indexed to match s.cpuIDs.
func (s *Sampler) sampleInterrupts(out *Sample) {
	raw, err := s.files.read(filepath.Join(s.ProcRoot, "interrupts"))
	if err != nil {
		return
	}

	totals, ok := parseInterruptTotals(raw, len(s.cpuIDs), s.interrupts)
	if !ok {
		return
	}
	s.interrupts = totals

	cur := s.curInterrupt
	if cur == nil {
		cur = make(map[int64]uint64, len(s.cpuIDs))
	}
	clear(cur)
	for i, id := range s.cpuIDs {
		if i >= len(totals) {
			break
		}
		cur[id] = totals[i]
		if prev, ok := s.prevInterrupt[id]; ok && !s.prevAt.IsZero() {
			out.InterruptsPerCPU[i] = deltaUint64(prev, totals[i])
		}
	}
	s.prevInterrupt, s.curInterrupt = cur, s.prevInterrupt
}

// parseInterruptTotals sums every numeric per-CPU column across all IRQ
// lines in /proc/interrupts' format: a header line of "CPU0 CPU1 ...",
// then one line per IRQ of "label: count0 count1 ... description".
// Non-numeric IRQ lines (a description-only trailer) and non-numeric
// trailing columns are simply not counted — /proc/interrupts has no fixed
// column count across kernel versions. The sums are written into buf,
// reused when it is large enough, so a steady sample allocates nothing.
func parseInterruptTotals(raw []byte, numCPUs int, buf []uint64) ([]uint64, bool) {
	header, raw, found := bytes.Cut(raw, newline)
	if !found && len(header) == 0 {
		return nil, false
	}
	// Header line establishes how many CPU columns exist; cap at numCPUs
	// so a mismatch with s.cpuIDs (a CPU came online between reads)
	// degrades gracefully instead of panicking on an out-of-range index.
	n := 0
	for rest := header; ; n++ {
		var field []byte
		if field, rest = nextField(rest); len(field) == 0 {
			break
		}
	}
	if numCPUs > 0 && numCPUs < n {
		n = numCPUs
	}
	totals := buf[:0]
	if cap(totals) < n {
		totals = make([]uint64, 0, n)
	}
	totals = totals[:n]
	clear(totals)

	for len(raw) > 0 {
		var line []byte
		line, raw, _ = bytes.Cut(raw, newline)
		label, rest := nextField(line) // the IRQ label, "N:" or "NMI:"
		if len(label) == 0 {
			continue
		}
		for i := 0; i < n; i++ {
			var field []byte
			field, rest = nextField(rest)
			if len(field) == 0 {
				break
			}
			v, ok := parseDecimal(field)
			if !ok {
				continue // reached the description column, or a non-numeric IRQ line
			}
			totals[i] += v
		}
	}
	return totals, true
}

// samplePSI parses /proc/pressure/{cpu,memory,io}'s "some"/"full" lines'
// avg10 field — ADR-0011: "el indicador más temprano de degradación
// disponible en Linux." Older kernels expose only "some" for cpu; a
// missing line or file is left at zero rather than treated as an error,
// since PSI support itself is a kernel config option.
func (s *Sampler) samplePSI(out *Sample) {
	if raw, err := s.files.read(filepath.Join(s.ProcRoot, "pressure", "cpu")); err == nil {
		if v, ok := psiAvg10(raw, "some"); ok {
			out.PSICPUSome10 = v
		}
	}
	if raw, err := s.files.read(filepath.Join(s.ProcRoot, "pressure", "memory")); err == nil {
		if v, ok := psiAvg10(raw, "some"); ok {
			out.PSIMemSome10 = v
		}
		if v, ok := psiAvg10(raw, "full"); ok {
			out.PSIMemFull10 = v
		}
	}
	if raw, err := s.files.read(filepath.Join(s.ProcRoot, "pressure", "io")); err == nil {
		if v, ok := psiAvg10(raw, "some"); ok {
			out.PSIIOSome10 = v
		}
		if v, ok := psiAvg10(raw, "full"); ok {
			out.PSIIOFull10 = v
		}
	}
}

// psiAvg10 returns the avg10 value of the "some" or "full" line of a PSI
// file's content.
func psiAvg10(raw []byte, line string) (float32, bool) {
	for len(raw) > 0 {
		var l []byte
		l, raw, _ = bytes.Cut(raw, newline)
		kind, rest := nextField(l)
		if string(kind) != line {
			continue
		}
		for {
			var field []byte
			if field, rest = nextField(rest); len(field) == 0 {
				break
			}
			if v, ok := bytes.CutPrefix(field, []byte("avg10=")); ok {
				n, err := strconv.ParseFloat(string(v), 32)
				if err != nil {
					return 0, false
				}
				return float32(n), true
			}
		}
	}
	return 0, false
}
