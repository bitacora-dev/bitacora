package transport

import (
	"sync"

	"github.com/klauspost/compress/zstd"
)

// batchEncoderWindow bounds the encoder's match window. A batch is at most
// DefaultBackfillBatchSize items and, compressed, at most DefaultMaxBodyBytes;
// batches below 1 MiB, the usual case, compress to exactly the bytes the
// default encoder produced, and larger ones still decode with any zstd
// decoder at a marginally lower ratio.
const batchEncoderWindow = 1 << 20

// batchEncoder is shared by every send. Building a zstd encoder per batch
// allocated about 40 MiB each time and was 95% of the agent's allocation
// (ADR-0024 investigation); one encoder with a single block encoder and the
// low-memory tables keeps about 2.5 MiB resident instead. EncodeAll is safe
// for concurrent use; with concurrency 1 concurrent callers simply take
// turns, which costs nothing for the agent's one sender goroutine.
var batchEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
	return zstd.NewWriter(nil,
		zstd.WithEncoderConcurrency(1),
		zstd.WithLowerEncoderMem(true),
		zstd.WithWindowSize(batchEncoderWindow),
	)
})

func compressZstd(data []byte) ([]byte, error) {
	enc, err := batchEncoder()
	if err != nil {
		return nil, err
	}
	return enc.EncodeAll(data, nil), nil
}

func decompressZstd(data []byte) ([]byte, error) {
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	return dec.DecodeAll(data, nil)
}
