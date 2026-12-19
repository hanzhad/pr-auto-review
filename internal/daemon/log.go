package daemon

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/hanzhad/pr-auto-review/internal/secret"
)

const DefaultMaxLogBytes int64 = 2 << 20

type RotatingLog struct {
	mu       sync.Mutex
	cur, bak string
	maxBytes int64
	f        *os.File
	size     int64
}

func NewRotatingLog(rtDir string, maxPerFile int64) (*RotatingLog, error) {
	if maxPerFile <= 0 {
		maxPerFile = DefaultMaxLogBytes
	}
	l := &RotatingLog{cur: filepath.Join(rtDir, "daemon.log"), bak: filepath.Join(rtDir, "daemon.log.1"), maxBytes: maxPerFile}
	return l, cmp.Or(secret.EnsureRuntimeDir(rtDir), checkReg(l.cur), checkReg(l.bak))
}

func (l *RotatingLog) open() error {
	f, err := os.OpenFile(l.cur, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if info, sErr := f.Stat(); cmp.Or(f.Chmod(0o600), sErr) != nil {
		_ = f.Close()
		return cmp.Or(sErr, errors.New("chmod log failed"))
	} else {
		l.f, l.size = f, info.Size()
	}
	return nil
}

func (l *RotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := cmp.Or(checkReg(l.cur), checkReg(l.bak)); err != nil || int64(len(p)) > l.maxBytes {
		return 0, cmp.Or(err, errors.New("log entry too large"))
	}
	if l.f == nil {
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	if l.size > 0 && l.size+int64(len(p)) > l.maxBytes {
		_ = l.f.Close()
		l.f = nil
		if os.Rename(l.cur, l.bak) != nil {
			return 0, errors.New("rotate failed")
		}
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

func (l *RotatingLog) Tail(n int) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := cmp.Or(checkReg(l.cur), checkReg(l.bak)); err != nil || n <= 0 {
		return []string{}, err
	}
	var lines []string
	for _, p := range []string{l.bak, l.cur} {
		if data, err := os.ReadFile(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		} else {
			for _, s := range strings.Split(string(data), "\n") {
				if s = strings.TrimRight(s, "\r"); s != "" {
					lines = append(lines, s)
				}
			}
		}
	}
	return lines[max(0, len(lines)-n):], nil
}

func (l *RotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var err error
	if l.f != nil {
		err, l.f = l.f.Close(), nil
	}
	return err
}

func checkReg(p string) error {
	if info, err := os.Lstat(p); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular()) {
		return errors.New("file must be regular")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
