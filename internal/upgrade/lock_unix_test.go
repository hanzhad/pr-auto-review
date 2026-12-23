//go:build linux || darwin

package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestHostLockAcquireContentionAndIdempotentRelease(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "upgrade.lock")
	lock := NewFileLock(lockPath)

	lease, err := lock.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire unexpected error: %v", err)
	}
	if lease.Path() != lockPath {
		t.Fatalf("lease.Path() = %q, want %q", lease.Path(), lockPath)
	}

	raw, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", lockPath, err)
	}
	var owner LockOwnerInfo
	if err := json.Unmarshal(raw, &owner); err != nil {
		t.Fatalf("unmarshal LockOwnerInfo: %v (raw=%q)", err, string(raw))
	}
	if owner.PID != os.Getpid() {
		t.Fatalf("owner.PID = %d, want %d", owner.PID, os.Getpid())
	}

	contender := NewFileLock(lockPath)
	_, err = contender.Acquire(context.Background())
	if !errors.Is(err, ErrUpgradeLocked) {
		t.Fatalf("contending Acquire err = %v, want ErrUpgradeLocked", err)
	}
	if !strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
		t.Fatalf("ErrUpgradeLocked %q missing holder PID %d", err.Error(), os.Getpid())
	}

	if err := lease.Release(); err != nil {
		t.Fatalf("first Release unexpected error: %v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("second Release unexpected error: %v", err)
	}

	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lockfile must remain on disk after Release: %v", err)
	}

	lease2, err := contender.Acquire(context.Background())
	if err != nil {
		t.Fatalf("re-Acquire after Release unexpected error: %v", err)
	}
	if err := lease2.Release(); err != nil {
		t.Fatalf("lease2.Release unexpected error: %v", err)
	}
}

func TestHostLockRecoversAfterCrashedHolder(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "upgrade.lock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperLockCrash$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_HELPER_LOCK_CRASH=1",
		"UPGRADE_LOCK_TEST_PATH="+lockPath,
	)

	err := cmd.Run()
	if err == nil {
		t.Fatal("expected crashed helper to exit non-zero")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("helper exit err = %v, want exit code 42", err)
	}

	if _, statErr := os.Stat(lockPath); statErr != nil {
		t.Fatalf("stale lockfile should exist after crash: %v", statErr)
	}

	lock := NewFileLock(lockPath)
	lease, err := lock.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire after holder crash failed: %v", err)
	}
	defer func() { _ = lease.Release() }()

	raw, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", lockPath, err)
	}
	var owner LockOwnerInfo
	if err := json.Unmarshal(raw, &owner); err != nil {
		t.Fatalf("unmarshal LockOwnerInfo: %v", err)
	}
	if owner.PID != os.Getpid() {
		t.Fatalf("recovered owner.PID = %d, want %d", owner.PID, os.Getpid())
	}
}

func TestHelperLockCrash(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_LOCK_CRASH") != "1" {
		return
	}
	lockPath := os.Getenv("UPGRADE_LOCK_TEST_PATH")
	lock := NewFileLock(lockPath)
	if _, err := lock.Acquire(context.Background()); err != nil {
		os.Exit(99)
	}
	os.Exit(42)
}
