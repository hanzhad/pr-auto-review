//go:build !linux && !darwin

package upgrade

import "context"

// Acquire returns ErrLockUnavailable on unsupported platforms.
func (l *FileLock) Acquire(context.Context) (LockLease, error) {
	return nil, wrapErr(ErrLockUnavailable, "file locking requires linux or darwin", nil)
}
func mapFSError(err error, _ string) error { return err }
