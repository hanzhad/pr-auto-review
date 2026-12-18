//go:build linux || darwin

package secret

import (
	"fmt"
	"io/fs"

	"golang.org/x/sys/unix"
)

func fileIdentityKey(prefix, path string, _ fs.FileInfo) (string, bool) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return "", false
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return "", false
	}
	return fmt.Sprintf("%s:%d:%d.%d:%d.%d", prefix, st.Ino, st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec), true
}
