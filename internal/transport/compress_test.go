package transport

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func sampleBatchBytes() []byte {
	return []byte(strings.Repeat("gauge node_cpu_seconds_total{cpu=\"3\",mode=\"idle\"} 12345.6\n", 400))
}

// The shared encoder must produce exactly what a fresh default encoder
// produced before, so the hub sees the same bytes on the wire.
func TestCompressZstdMatchesFreshDefaultEncoder(t *testing.T) {
	data := sampleBatchBytes()
	fresh, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	want := fresh.EncodeAll(data, nil)
	_ = fresh.Close()

	for i := 0; i < 3; i++ {
		got, err := compressZstd(data)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("call %d: compressed bytes differ from a fresh default encoder", i)
		}
		round, err := decompressZstd(got, DefaultMaxDecompressedBytes)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(round, data) {
			t.Fatalf("call %d: round trip changed the payload", i)
		}
	}
}

func TestCompressZstdIsSafeForConcurrentUse(t *testing.T) {
	data := sampleBatchBytes()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				got, err := compressZstd(data)
				if err != nil {
					t.Error(err)
					return
				}
				if round, err := decompressZstd(got, DefaultMaxDecompressedBytes); err != nil || !bytes.Equal(round, data) {
					t.Errorf("concurrent round trip failed: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// ADR-0024: building a zstd encoder per batch allocated tens of MiB per send
// and was 95% of the agent's allocation. Reusing one keeps a send to roughly
// the size of its output.
func TestCompressZstdDoesNotBuildAnEncoderPerCall(t *testing.T) {
	data := sampleBatchBytes()
	if _, err := compressZstd(data); err != nil { // warm the shared encoder
		t.Fatal(err)
	}
	const calls = 20
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < calls; i++ {
		if _, err := compressZstd(data); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	perCall := (after.TotalAlloc - before.TotalAlloc) / calls
	if perCall > 256<<10 {
		t.Fatalf("compressZstd allocates %d bytes per call, want <= 256 KiB", perCall)
	}
}

// Batches above the encoder window still round-trip through the hub's
// decoder; only their compression ratio may differ slightly.
func TestCompressZstdRoundTripsBatchesLargerThanTheWindow(t *testing.T) {
	data := bytes.Repeat(sampleBatchBytes(), 120) // ~2.8 MiB raw
	if len(data) <= batchEncoderWindow {
		t.Fatalf("fixture is %d bytes, want more than the %d-byte window", len(data), batchEncoderWindow)
	}
	got, err := compressZstd(data)
	if err != nil {
		t.Fatal(err)
	}
	round, err := decompressZstd(got, DefaultMaxDecompressedBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(round, data) {
		t.Fatal("round trip changed a payload larger than the window")
	}
}

// A tiny compressed body that expands past the limit must be refused instead
// of being materialised in memory (zstd bombs compress ~1000:1 or better).
func TestDecompressZstdRefusesOversizedOutput(t *testing.T) {
	const limit = 1 << 20
	bomb, err := compressZstd(make([]byte, 4*limit))
	if err != nil {
		t.Fatal(err)
	}
	if len(bomb) > 4096 {
		t.Fatalf("test payload should be tiny, got %d bytes", len(bomb))
	}
	if _, err := decompressZstd(bomb, limit); !errors.Is(err, errDecompressedTooLarge) {
		t.Fatalf("expected errDecompressedTooLarge, got %v", err)
	}
	ok, err := compressZstd(make([]byte, limit))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decompressZstd(ok, limit); err != nil || len(got) != limit {
		t.Fatalf("a body exactly at the limit must decode, got len=%d err=%v", len(got), err)
	}
}

// A streaming encoder writes frames without a declared content size, so the
// limit cannot rely on the frame header.
func TestDecompressZstdLimitsFramesWithoutContentSize(t *testing.T) {
	const limit = 64 << 10
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, 8*limit)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := decompressZstd(buf.Bytes(), limit); !errors.Is(err, errDecompressedTooLarge) {
		t.Fatalf("expected errDecompressedTooLarge, got %v", err)
	}
}

// Many small frames whose sum exceeds the limit must be refused too.
func TestDecompressZstdLimitsConcatenatedFrames(t *testing.T) {
	const limit = 64 << 10
	frame, err := compressZstd(make([]byte, limit/2+1))
	if err != nil {
		t.Fatal(err)
	}
	two := append(append([]byte{}, frame...), frame...)
	if _, err := decompressZstd(two, limit); !errors.Is(err, errDecompressedTooLarge) {
		t.Fatalf("expected errDecompressedTooLarge, got %v", err)
	}
	if _, err := decompressZstd(frame, limit); err != nil {
		t.Fatalf("a single frame under the limit must decode: %v", err)
	}
}

func TestDecompressZstdGarbageIsNotTooLarge(t *testing.T) {
	_, err := decompressZstd([]byte("definitely not zstd"), 1<<20)
	if err == nil || errors.Is(err, errDecompressedTooLarge) {
		t.Fatalf("expected a plain decode error, got %v", err)
	}
}
