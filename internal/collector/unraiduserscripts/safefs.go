package unraiduserscripts

import (
	"errors"
	"io"
	"os"
	"syscall"
	"time"
)

// errUnsafe is a path component that is a symbolic link, not of the expected
// type, or (under /tmp) not owned by the expected user or writable by group
// or others. It counts as "cannot be read" for the entry (ADR-0034 section 1).
var errUnsafe = errors.New("unsafe path component")

// walker opens paths below an anchor directory one component at a time,
// each relative to the previous one with O_NOFOLLOW, because O_NOFOLLOW alone
// only protects the last component (ADR-0034 section 1). The anchor itself
// (/boot, /tmp) is opened normally.
//
// With checkOwner set, every directory below the anchor must be owned by
// owner and not writable by group or others. That is the /tmp rule: /tmp is
// writable by anyone and the agent runs as root on Unraid. /boot is vfat, with
// no Unix ownership or modes, so it gets no permission check (owner's facts
// of 2026-12-31), only the no-symlink walk.
type walker struct {
	anchor     string
	checkOwner bool
	owner      uint32
}

// validComponent rejects anything that is not a single path component.
func validComponent(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] == '/' || name[i] == 0 {
			return false
		}
	}
	return true
}

// fileSig is what decides whether a file is read again: it is only re-read
// when its size or modification time changed (ADR-0034 section 5).
type fileSig struct {
	size  int64
	mtime time.Time
}

// readBounded reads at most limit bytes from the start of f. truncated is
// true when the file holds more.
func readBounded(f *os.File, limit int) (data []byte, truncated bool, err error) {
	buf := make([]byte, limit+1)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	if n > limit {
		return buf[:limit], true, nil
	}
	return buf[:n], false, nil
}

// isNotExist is true for a missing file or directory.
func isNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT)
}
