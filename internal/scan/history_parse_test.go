package scan

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanHistoryControlByteInMessage(t *testing.T) {
	repoDir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=12345+user@users.noreply.github.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=12345+user@users.noreply.github.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "note.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "note.txt")
	msg := "feat: x\n\n\x1e" + "private" + "@" + "corp.invalid\n"
	run("commit", "--no-gpg-sign", "-m", msg)

	findings, err := ScanHistory(repoDir, []string{"--all"}, nil)
	if err != nil {
		t.Fatalf("ScanHistory error: %v", err)
	}
	joined := strings.Join(findings, "\n")
	if !strings.Contains(joined, "[message]:3: email") {
		t.Fatalf("expected email finding for message with 0x1e byte, got %v", findings)
	}
}

func TestParseHistoryRecordMalformed(t *testing.T) {
	if _, _, _, _, err := parseHistoryRecord("truncated-record"); err == nil {
		t.Fatal("expected error for malformed git log record")
	}
}
