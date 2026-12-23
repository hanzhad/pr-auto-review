package upgrade

import (
	"context"
	"time"
)

type LockOwnerInfo struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}
type LockLease interface {
	Path() string
	Release() error
}
type HostLock interface {
	Acquire(ctx context.Context) (LockLease, error)
}
type FileLock struct{ path string }

func NewFileLock(path string) *FileLock { return &FileLock{path: path} }
