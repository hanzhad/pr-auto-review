//go:build !linux && !darwin

package secret

import (
	"fmt"
	"io/fs"
)

func fileIdentityKey(prefix, _ string, info fs.FileInfo) (string, bool) {
	if info == nil || !info.Mode().IsRegular() {
		return "", false
	}
	return fmt.Sprintf("%s:%d", prefix, info.ModTime().UnixNano()), true
}
