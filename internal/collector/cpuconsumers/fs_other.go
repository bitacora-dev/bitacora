//go:build !linux

package cpuconsumers

import (
	"errors"
	"io"
	"os"
)

// listDirs is the portable fallback; the collector only runs on Linux,
// where fs_linux.go avoids os.ReadDir's per-entry allocations.
func (c *Collector) listDirs(dir string, names []string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return names, err
	}
	for _, e := range entries {
		if e.IsDir() {
			names = keepName(names, []byte(e.Name()), maxListed)
		}
	}
	return names, nil
}

func readInto(p string, buf []byte) (int, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n, err := io.ReadFull(f, buf)
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}
