//go:build linux

package cpuconsumers

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"

	"golang.org/x/sys/unix"
)

// direntBufSize is the reusable getdents buffer. A cgroup directory holds
// a few dozen interface files plus its children; 32 KiB reads most in one
// call and the loop handles the rest.
const direntBufSize = 32 << 10

// listDirs returns, in name order, at most maxListed names of dir's
// subdirectories (see keepName); names is reused as the backing array.
// It reads the directory with getdents into a buffer kept across cycles,
// so only the names it keeps allocate: os.ReadDir allocates an entry and a
// name for every interface file too, which on a real host was most of the
// collector's garbage (ADR-0033 section 3, ADR-0024).
func (c *Collector) listDirs(dir string, names []string) ([]string, error) {
	// O_NOFOLLOW: cgroupfs has no symlinks, so one here is never a cgroup.
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return names, &fs.PathError{Op: "open", Path: dir, Err: err}
	}
	defer unix.Close(fd)
	if c.dirents == nil {
		c.dirents = make([]byte, direntBufSize)
	}
	for {
		n, err := unix.ReadDirent(fd, c.dirents)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return names, &fs.PathError{Op: "getdents", Path: dir, Err: err}
		}
		if n <= 0 {
			return names, nil
		}
		buf := c.dirents[:n]
		for len(buf) > 0 {
			// struct linux_dirent64: d_ino u64, d_off s64, d_reclen u16,
			// d_type u8, d_name NUL-terminated.
			if len(buf) < 19 {
				return names, fmt.Errorf("short dirent in %s", dir)
			}
			reclen := int(binary.NativeEndian.Uint16(buf[16:18]))
			if reclen < 19 || reclen > len(buf) {
				return names, fmt.Errorf("bad dirent length in %s", dir)
			}
			typ, name := buf[18], buf[19:reclen]
			buf = buf[reclen:]
			for i, b := range name {
				if b == 0 {
					name = name[:i]
					break
				}
			}
			if len(name) == 0 || (name[0] == '.' && (len(name) == 1 || (len(name) == 2 && name[1] == '.'))) {
				continue
			}
			if typ == unix.DT_UNKNOWN {
				var st unix.Stat_t
				if unix.Lstat(dir+"/"+string(name), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
					continue
				}
			} else if typ != unix.DT_DIR {
				continue
			}
			names = keepName(names, name, maxListed)
		}
	}
}

// readInto reads at most len(buf) bytes of the file at p into buf. It does
// not follow a symlink: neither cgroupfs nor /proc/stat has one, so one is
// never the file this collector means to read.
func readInto(p string, buf []byte) (int, error) {
	fd, err := unix.Open(p, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return 0, &fs.PathError{Op: "open", Path: p, Err: err}
	}
	defer unix.Close(fd)
	total := 0
	for total < len(buf) {
		n, err := unix.Read(fd, buf[total:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return total, &fs.PathError{Op: "read", Path: p, Err: err}
		}
		if n == 0 {
			break
		}
		total += n
	}
	return total, nil
}
