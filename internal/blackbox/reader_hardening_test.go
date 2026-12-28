package blackbox

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func craftFile(t *testing.T, h header, body int) string {
	t.Helper()
	raw := append(encodeHeader(h), make([]byte, body)...)
	p := filepath.Join(t.TempDir(), "bb")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDump_RejectsCraftedHeaders(t *testing.T) {
	good := newHeader(4)
	cases := map[string]header{
		"zero capacity with writes": {Magic: magic, Version: formatVersion, SampleSize: good.SampleSize, Capacity: 0, WriteIndex: 7},
		"huge capacity tiny file":   {Magic: magic, Version: formatVersion, SampleSize: good.SampleSize, Capacity: 0xFFFFFFFF, WriteIndex: 0xFFFFFFFF},
		"zero sample size":          {Magic: magic, Version: formatVersion, SampleSize: 0, Capacity: 4, WriteIndex: 2},
		"wrong sample size":         {Magic: magic, Version: formatVersion, SampleSize: good.SampleSize + 8, Capacity: 4, WriteIndex: 2},
		"huge sample size":          {Magic: magic, Version: formatVersion, SampleSize: 0xFFFFFFFF, Capacity: 0xFFFFFFFF, WriteIndex: 1},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			p := craftFile(t, h, 128)
			if _, err := Dump(p); err == nil {
				t.Fatal("expected an error for a crafted header")
			}
		})
	}
}

func TestDump_RejectsOversizedFile(t *testing.T) {
	h := newHeader(maxCapacity + 1)
	p := craftFile(t, h, 0)
	if _, err := Dump(p); err == nil {
		t.Fatal("expected an error for a capacity above the maximum")
	}
}

func FuzzDump(f *testing.F) {
	good := newHeader(2)
	good.WriteIndex = 1
	f.Add(append(encodeHeader(good), make([]byte, 2*sampleEncodedSize)...))
	f.Add(encodeHeader(newHeader(0)))
	f.Add([]byte("short"))
	f.Add(append(encodeHeader(header{Magic: magic, Version: formatVersion, SampleSize: 1, Capacity: 0xFFFFFFFF, WriteIndex: 9}), 1, 2, 3))
	f.Fuzz(func(t *testing.T, data []byte) {
		p := filepath.Join(t.TempDir(), "bb")
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Skip()
		}
		_, _ = Dump(p)
	})
}

// A sparse file is cheap to create but Dump reads it into memory and then
// decodes it, so the cap must bound the worst case (raw bytes plus decoded
// samples) to roughly 100 MB. The writer always uses DefaultCapacity (900).
func TestDump_WorstCaseAllocationIsBounded(t *testing.T) {
	big := newHeader(65536) // above any real ring
	p := craftFile(t, big, 0)
	if err := os.Truncate(p, int64(headerSize)+65536*int64(sampleEncodedSize)); err != nil {
		t.Fatal(err)
	}
	if _, err := Dump(p); err == nil {
		t.Fatal("a ring of 65536 samples must be refused")
	}

	max := newHeader(maxCapacity)
	max.WriteIndex = uint64(maxCapacity)
	p = craftFile(t, max, 0)
	if err := os.Truncate(p, int64(headerSize)+int64(maxCapacity)*int64(sampleEncodedSize)); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	samples, err := Dump(p)
	runtime.ReadMemStats(&after)
	if err != nil || len(samples) != maxCapacity {
		t.Fatalf("a maximal valid ring must decode: %d samples, err %v", len(samples), err)
	}
	if used := after.TotalAlloc - before.TotalAlloc; used > 110<<20 {
		t.Fatalf("worst case allocated %d MB, want about 100 MB or less", used>>20)
	}
}
