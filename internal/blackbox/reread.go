package blackbox

import (
	"errors"
	"os"
	"syscall"
)

// fileCache keeps the /proc and /sys files the sampler reads every second
// open and re-reads them with one pread at offset 0.
//
// Opening, reading and closing a file costs four to five system calls, and
// the path lookup behind open is the expensive part of a sysfs read. On a
// many-core host the sampler reads two sysfs files per logical CPU plus every
// hwmon temperature input each second, so the open/close pairs alone used to
// cost more than ADR-0011's whole "< 0,5 % de un core" target (ADR-0024
// investigation). procfs and sysfs regenerate a file's content whenever it is
// read from offset 0, so a kept descriptor returns exactly what a fresh open
// would: the values recorded do not change, only how they are read.
//
// A descriptor that stops working (a CPU went offline, a hwmon device was
// unbound) is closed and dropped, and the next read opens the path again, so
// a file that comes back is picked up one sample later, as before.
type fileCache struct {
	files map[string]*cachedFile
}

type cachedFile struct {
	f   *os.File
	fd  int
	buf []byte
}

// initialReadBuffer holds any sysfs attribute (they are at most one page)
// and small procfs files in one read; larger files grow the buffer once.
const initialReadBuffer = 4096

// maxReadBuffer bounds the buffer of a single file. /proc/interrupts on a
// 64-CPU host with hundreds of IRQ lines is well below it.
const maxReadBuffer = 4 << 20

func newFileCache() *fileCache {
	return &fileCache{files: map[string]*cachedFile{}}
}

// read returns the current content of path. The returned slice is only valid
// until the next read of the same path.
func (c *fileCache) read(path string) ([]byte, error) {
	if cf, ok := c.files[path]; ok {
		data, err := cf.read()
		if err == nil {
			return data, nil
		}
		// The descriptor went stale; retry once on a fresh open below.
		c.drop(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	cf := &cachedFile{f: f, fd: int(f.Fd()), buf: make([]byte, initialReadBuffer)}
	data, err := cf.read()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	c.files[path] = cf
	return data, nil
}

// forget closes path's descriptor, if one is open.
func (c *fileCache) drop(path string) {
	if cf, ok := c.files[path]; ok {
		_ = cf.f.Close()
		delete(c.files, path)
	}
}

// close releases every descriptor.
func (c *fileCache) close() {
	for path := range c.files {
		c.drop(path)
	}
}

// read fills the buffer with one pread from offset 0. A read that fills the
// whole buffer may have been cut short, so the buffer doubles and the file is
// read again from the start: the content always comes from a single read,
// never from two reads stitched together.
func (cf *cachedFile) read() ([]byte, error) {
	for {
		n, err := pread(cf.fd, cf.buf)
		if err != nil {
			return nil, err
		}
		if n < len(cf.buf) {
			return cf.buf[:n], nil
		}
		if len(cf.buf) >= maxReadBuffer {
			return nil, errFileTooLarge
		}
		cf.buf = make([]byte, 2*len(cf.buf))
	}
}

var errFileTooLarge = errors.New("file larger than the read buffer limit")

func pread(fd int, buf []byte) (int, error) {
	for {
		n, err := syscall.Pread(fd, buf, 0)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return n, err
	}
}
