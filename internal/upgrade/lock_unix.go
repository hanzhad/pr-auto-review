//go:build linux || darwin

package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type fileLockLease struct {
	path string
	file *os.File
	once sync.Once
	err  error
}

func (l *fileLockLease) Path() string { return l.path }
func (l *fileLockLease) Release() error {
	l.once.Do(func() { l.err = errors.Join(syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN), l.file.Close()) })
	return l.err
}
func (l *FileLock) Acquire(ctx context.Context) (LockLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, wrapErr(ErrNetwork, err.Error(), err)
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return nil, mapFSError(err, l.path)
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, mapFSError(err, l.path)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		defer func() { _ = f.Close() }()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			msg, o := "upgrade lock held by another process", LockOwnerInfo{}
			_, _ = f.Seek(0, io.SeekStart)
			if raw, re := io.ReadAll(io.LimitReader(f, 4096)); re == nil && json.Unmarshal(raw, &o) == nil && o.PID > 0 {
				msg = fmt.Sprintf("upgrade lock held by PID %d since %s", o.PID, o.StartedAt.Format(time.RFC3339))
			}
			return nil, wrapErr(ErrUpgradeLocked, msg, err)
		}
		if errors.Is(err, syscall.ENOLCK) || errors.Is(err, syscall.EOPNOTSUPP) {
			return nil, wrapErr(ErrLockUnavailable, "flock unsupported on "+l.path, err)
		}
		return nil, mapFSError(err, l.path)
	}
	if data, err := json.Marshal(LockOwnerInfo{PID: os.Getpid(), StartedAt: time.Now().UTC()}); err == nil {
		_ = f.Truncate(0)
		_, _ = f.Seek(0, io.SeekStart)
		_, _ = f.Write(data)
		_ = f.Sync()
	}
	return &fileLockLease{path: l.path, file: f}, nil
}
func mapFSError(err error, path string) error {
	switch {
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EROFS):
		return wrapErr(ErrPermissionDenied, "permission denied for "+path, err)
	case errors.Is(err, syscall.EXDEV):
		return wrapErr(ErrCrossDeviceRename, "cross-device rename for "+path, err)
	}
	return err
}
