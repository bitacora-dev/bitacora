//go:build linux

package unraiduserscripts

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// openDir opens anchor/parts... as a directory. The caller closes it.
func (w walker) openDir(parts ...string) (*os.File, error) {
	fd, err := unix.Open(w.anchor, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		next, err := openatDir(fd, part)
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
		if w.checkOwner {
			if err := checkDirOwner(fd, w.owner); err != nil {
				unix.Close(fd)
				return nil, err
			}
		}
	}
	return os.NewFile(uintptr(fd), w.anchor), nil
}

func openatDir(dirfd int, name string) (int, error) {
	if !validComponent(name) {
		return -1, errUnsafe
	}
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return -1, errUnsafe
		}
		return -1, err
	}
	return fd, nil
}

func checkDirOwner(fd int, owner uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Uid != owner || st.Mode&0o022 != 0 {
		return errUnsafe
	}
	return nil
}

// statIn returns the signature of name inside dir without following a
// symbolic link. os.ErrNotExist when absent; errUnsafe when it is not a
// regular file.
func statIn(dir *os.File, name string) (fileSig, error) {
	if !validComponent(name) {
		return fileSig{}, errUnsafe
	}
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return fileSig{}, os.ErrNotExist
		}
		return fileSig{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fileSig{}, errUnsafe
	}
	return fileSig{size: st.Size, mtime: time.Unix(st.Mtim.Unix())}, nil
}

// entryIsDir reports, without following a link, whether name inside dir is a
// directory; errUnsafe for a symbolic link.
func entryIsDir(dir *os.File, name string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return false, errUnsafe
	case unix.S_IFDIR:
		return true, nil
	}
	return false, nil
}

// openFileIn opens name inside dir read-only, without following a link and
// without blocking on a FIFO, and checks it is a regular file.
func openFileIn(dir *os.File, name string) (*os.File, fileSig, error) {
	if !validComponent(name) {
		return nil, fileSig{}, errUnsafe
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fileSig{}, errUnsafe
		}
		if errors.Is(err, unix.ENOENT) {
			return nil, fileSig{}, os.ErrNotExist
		}
		return nil, fileSig{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, fileSig{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		unix.Close(fd)
		return nil, fileSig{}, errUnsafe
	}
	return os.NewFile(uintptr(fd), name), fileSig{size: st.Size, mtime: time.Unix(st.Mtim.Unix())}, nil
}

// openDirAt opens the directory name inside dir without following a link,
// applying the ownership rule when w checks owners.
func (w walker) openDirAt(dir *os.File, name string) (*os.File, error) {
	fd, err := openatDir(int(dir.Fd()), name)
	if err != nil {
		return nil, err
	}
	if w.checkOwner {
		if err := checkDirOwner(fd, w.owner); err != nil {
			unix.Close(fd)
			return nil, err
		}
	}
	return os.NewFile(uintptr(fd), name), nil
}
