//go:build linux

package secret

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func IsTmpfs(path string) bool {
	if path == "" {
		return false
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	for cur := filepath.Clean(path); ; cur = filepath.Dir(cur) {
		if _, err := os.Stat(cur); err == nil {
			var st unix.Statfs_t
			return unix.Statfs(cur, &st) == nil && int64(st.Type) == int64(unix.TMPFS_MAGIC)
		} else if !errors.Is(err, os.ErrNotExist) || filepath.Dir(cur) == cur {
			return false
		}
	}
}
