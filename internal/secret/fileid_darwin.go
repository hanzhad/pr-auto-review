//go:build darwin

package secret

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func fileIdentityKey(prefix, path string, info fs.FileInfo) (string, bool) {
	if info == nil {
		var err error
		info, err = os.Lstat(path)
		if err != nil {
			return "", false
		}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return "", false
	}
	return fmt.Sprintf("%s:%d:%d.%d:%d.%d", prefix, st.Ino, st.Mtimespec.Sec, st.Mtimespec.Nsec, st.Ctimespec.Sec, st.Ctimespec.Nsec), true
}
