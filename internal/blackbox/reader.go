package blackbox

import (
	"fmt"
	"io"
	"os"
)

// maxCapacity bounds the ring size Dump will accept (about 4.5 h at 1 Hz,
// 18x DefaultCapacity), so a crafted header cannot drive allocation.
const maxCapacity = 1 << 14

// Dump reads every sample from a blackbox file at path, oldest first,
// without needing the agent or an mmap — ADR-0011: "el formato del
// fichero de caja negra debe ser legible sin el agente [...] sobre un
// fichero copiado desde otra máquina." A plain read is enough since the
// format is just a fixed header followed by fixed-size records.
//
// A ring that hasn't wrapped yet (WriteIndex < Capacity) has unwritten,
// all-zero slots past WriteIndex; Dump returns only the slots that have
// actually been written.
func Dump(path string) ([]Sample, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading blackbox file %s: %w", path, err)
	}
	defer f.Close()
	// The largest legitimate file is a full ring at maxCapacity; refuse
	// anything bigger before reading it into memory.
	maxFile := int64(headerSize) + int64(maxCapacity)*int64(sampleEncodedSize)
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("reading blackbox file %s: %w", path, err)
	}
	if info.Size() > maxFile {
		return nil, fmt.Errorf("blackbox file %s is larger than any valid ring (max %d bytes)", path, maxFile)
	}
	// Exactly one allocation of the file's size (bounded above); a file that
	// grows meanwhile is read only up to that size.
	raw := make([]byte, info.Size())
	if _, err := io.ReadFull(f, raw); err != nil {
		return nil, fmt.Errorf("reading blackbox file %s: %w", path, err)
	}

	h, err := decodeHeader(raw)
	if err != nil {
		return nil, err
	}

	// The header is untrusted: validate it against this build's record
	// layout and against the bytes actually present before using it for
	// arithmetic or allocation.
	if int64(h.SampleSize) != int64(sampleEncodedSize) {
		return nil, fmt.Errorf("blackbox file %s: record size %d does not match this build (%d)", path, h.SampleSize, sampleEncodedSize)
	}
	if h.Capacity == 0 || h.Capacity > maxCapacity {
		return nil, fmt.Errorf("blackbox file %s: invalid capacity %d (max %d)", path, h.Capacity, maxCapacity)
	}
	available := uint64(len(raw)-headerSize) / uint64(h.SampleSize)

	written := h.WriteIndex
	if written > uint64(h.Capacity) {
		written = uint64(h.Capacity)
	}

	// Oldest-first order: if the ring has wrapped, the oldest surviving
	// sample is at slot WriteIndex % Capacity; if it hasn't, the oldest
	// is simply slot 0.
	var start uint64
	if h.WriteIndex > uint64(h.Capacity) {
		start = h.WriteIndex % uint64(h.Capacity)
	}

	prealloc := written
	if prealloc > available {
		prealloc = available
	}
	samples := make([]Sample, 0, prealloc)
	for i := uint64(0); i < written; i++ {
		slot := (start + i) % uint64(h.Capacity)
		offset := headerSize + int(slot)*int(h.SampleSize)
		if offset+int(h.SampleSize) > len(raw) {
			return samples, fmt.Errorf("blackbox file %s truncated at record %d", path, slot)
		}
		s, err := decodeSample(raw[offset : offset+int(h.SampleSize)])
		if err != nil {
			return samples, fmt.Errorf("blackbox file %s: %w", path, err)
		}
		samples = append(samples, s)
	}
	return samples, nil
}
