package daemon_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/daemon"
)

func TestRotatingLogRotationBoundsAndTail(t *testing.T) {
	if daemon.DefaultMaxLogBytes != 2<<20 {
		t.Fatalf("DefaultMaxLogBytes = %d, want %d", daemon.DefaultMaxLogBytes, 2<<20)
	}

	rtDir := filepath.Join(t.TempDir(), "rt")
	const maxPerFile = 300
	log, err := daemon.NewRotatingLog(rtDir, maxPerFile)
	if err != nil {
		t.Fatalf("NewRotatingLog: %v", err)
	}
	t.Cleanup(func() { _ = log.Close() })

	// Empty log tails cleanly without error.
	if lines, err := log.Tail(10); err != nil || len(lines) != 0 {
		t.Fatalf("empty Tail = (%v, %v), want empty nil", lines, err)
	}

	const totalLines = 18
	for i := 1; i <= totalLines; i++ {
		line := fmt.Sprintf(`{"n":%02d,"msg":"%s"}`+"\n", i, strings.Repeat("x", 40))
		n, err := log.Write([]byte(line))
		if err != nil || n != len(line) {
			t.Fatalf("Write(%d) = (%d, %v)", i, n, err)
		}
		for _, name := range []string{"daemon.log", "daemon.log.1"} {
			if info, sErr := os.Lstat(filepath.Join(rtDir, name)); sErr == nil {
				if info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
					t.Fatalf("%s mode = %v, want regular 0600", name, info.Mode())
				}
				if info.Size() > maxPerFile {
					t.Fatalf("%s size = %d > maxPerFile %d", name, info.Size(), maxPerFile)
				}
			}
		}
	}

	entries, err := os.ReadDir(rtDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var totalBytes int64
	for _, e := range entries {
		if e.Name() != "daemon.log" && e.Name() != "daemon.log.1" {
			t.Fatalf("unexpected rotated log file %q", e.Name())
		}
		info, _ := e.Info()
		totalBytes += info.Size()
	}
	if totalBytes == 0 || totalBytes > 2*maxPerFile {
		t.Fatalf("total log bytes = %d, want in (0, %d]", totalBytes, 2*maxPerFile)
	}

	// Tail(5) returns the exact last 5 lines in chronological order across .1 and .log.
	tail5, err := log.Tail(5)
	if err != nil {
		t.Fatalf("Tail(5): %v", err)
	}
	if len(tail5) != 5 {
		t.Fatalf("Tail(5) len = %d, want 5 (%v)", len(tail5), tail5)
	}
	for idx, got := range tail5 {
		wantPrefix := fmt.Sprintf(`{"n":%02d,`, totalLines-5+idx+1)
		if !strings.HasPrefix(got, wantPrefix) {
			t.Fatalf("tail5[%d] = %q, want prefix %q", idx, got, wantPrefix)
		}
	}

	// Tail(0) returns empty slice.
	if lines, err := log.Tail(0); err != nil || len(lines) != 0 {
		t.Fatalf("Tail(0) = (%v, %v), want empty nil", lines, err)
	}

	// Tail(500) is bounded and returns all lines currently held in daemon.log.1 + daemon.log.
	allTail, err := log.Tail(500)
	if err != nil {
		t.Fatalf("Tail(500): %v", err)
	}
	if len(allTail) <= 5 || len(allTail) >= totalLines {
		t.Fatalf("expected rotated Tail(500) count in (5, %d), got %d", totalLines, len(allTail))
	}
	if !strings.HasPrefix(allTail[len(allTail)-1], fmt.Sprintf(`{"n":%02d,`, totalLines)) {
		t.Fatalf("last tailed line = %q, want n=%02d", allTail[len(allTail)-1], totalLines)
	}
}

func TestRotatingLogRejectsSymlinksAndCapsDefaultSize(t *testing.T) {
	t.Run("default_max_bytes_caps_at_2mib", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt-default")
		log, err := daemon.NewRotatingLog(rtDir, 0)
		if err != nil {
			t.Fatalf("NewRotatingLog(0): %v", err)
		}
		defer func() { _ = log.Close() }()
		if _, err := log.Write([]byte(`{"event":"probe"}` + "\n")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		lines, err := log.Tail(10)
		if err != nil || len(lines) != 1 {
			t.Fatalf("Tail = (%v, %v), want 1 line", lines, err)
		}
	})

	t.Run("rejects_symlink_log_targets", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt-sym")
		if err := os.MkdirAll(rtDir, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		decoy := filepath.Join(t.TempDir(), "decoy.log")
		if err := os.WriteFile(decoy, []byte("decoy\n"), 0o600); err != nil {
			t.Fatalf("WriteFile decoy: %v", err)
		}
		if err := os.Symlink(decoy, filepath.Join(rtDir, "daemon.log")); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		log, err := daemon.NewRotatingLog(rtDir, 512)
		if err == nil {
			defer func() { _ = log.Close() }()
			if _, wErr := log.Write([]byte("line\n")); wErr == nil {
				t.Fatal("expected Write to fail on symlink daemon.log")
			}
			if _, tErr := log.Tail(5); tErr == nil {
				t.Fatal("expected Tail to fail on symlink daemon.log")
			}
		}
		got, _ := os.ReadFile(decoy)
		if string(got) != "decoy\n" {
			t.Fatalf("symlink target mutated: %q", string(got))
		}
	})
}

func TestRotatingLogReopenRespectsMaxBytes(t *testing.T) {
	rtDir := filepath.Join(t.TempDir(), "rt-reopen")
	const maxPerFile = 300

	log1, err := daemon.NewRotatingLog(rtDir, maxPerFile)
	if err != nil {
		t.Fatalf("NewRotatingLog(1): %v", err)
	}
	firstLine := strings.Repeat("a", 289) + "\n"
	if n, err := log1.Write([]byte(firstLine)); err != nil || n != len(firstLine) {
		t.Fatalf("Write(1) = (%d, %v)", n, err)
	}
	if err := log1.Close(); err != nil {
		t.Fatalf("Close(1): %v", err)
	}

	log2, err := daemon.NewRotatingLog(rtDir, maxPerFile)
	if err != nil {
		t.Fatalf("NewRotatingLog(2): %v", err)
	}
	defer func() { _ = log2.Close() }()

	secondLine := strings.Repeat("b", 49) + "\n"
	if n, err := log2.Write([]byte(secondLine)); err != nil || n != len(secondLine) {
		t.Fatalf("Write(2) = (%d, %v)", n, err)
	}

	curInfo, err := os.Lstat(filepath.Join(rtDir, "daemon.log"))
	if err != nil {
		t.Fatalf("Lstat daemon.log: %v", err)
	}
	if curInfo.Size() > maxPerFile {
		t.Fatalf("reopened daemon.log size = %d > maxPerFile %d", curInfo.Size(), maxPerFile)
	}
	prevInfo, err := os.Lstat(filepath.Join(rtDir, "daemon.log.1"))
	if err != nil {
		t.Fatalf("Lstat daemon.log.1: %v", err)
	}
	if prevInfo.Size() != int64(len(firstLine)) {
		t.Fatalf("rotated daemon.log.1 size = %d, want %d", prevInfo.Size(), len(firstLine))
	}

	lines, err := log2.Tail(10)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(lines) != 2 || lines[0] != strings.TrimSuffix(firstLine, "\n") || lines[1] != strings.TrimSuffix(secondLine, "\n") {
		t.Fatalf("unexpected tailed lines after reopen rotation: %v", lines)
	}
}
