//go:build unix

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// describeOwner reports who owns path, for the preflight message. When path
// itself cannot be inspected it falls back to its parent directory.
func describeOwner(path string) string {
	for p := path; ; {
		if info, err := os.Lstat(p); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				return fmt.Sprintf("%s is owned by uid %d gid %d, mode %04o", p, st.Uid, st.Gid, info.Mode().Perm())
			}
			return p + " owner unknown"
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "owner unknown"
		}
		p = parent
	}
}
