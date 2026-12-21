package main_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var scanBinary string

func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "repo-scan-test-*")
	if err != nil {
		panic(err)
	}
	bin := filepath.Join(tmpDir, "repo-scan")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(tmpDir)
		panic("go build cmd/repo-scan failed: " + err.Error() + "\n" + string(out))
	}
	scanBinary = bin
	code := m.Run()
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

func runScanCLI(t *testing.T, dir string, extraEnv []string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(scanBinary, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extraEnv...)
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return 0, outBuf.String(), errBuf.String()
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("exec repo-scan %v: %v", args, err)
	}
	return exitErr.ExitCode(), outBuf.String(), errBuf.String()
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=12345+user@users.noreply.github.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=12345+user@users.noreply.github.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestRepoScanCLITreeAndDenyFile(t *testing.T) {
	dir := t.TempDir()
	cleanFile := filepath.Join(dir, "clean.txt")
	if err := os.WriteFile(cleanFile, []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runScanCLI(t, dir, nil, "--tree", dir)
	if code != 0 || !strings.Contains(stdout, "findings: 0") {
		t.Fatalf("clean --tree: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	secret := "private" + "@" + "corp.invalid"
	if err := os.WriteFile(filepath.Join(dir, "leak.txt"), []byte(secret+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runScanCLI(t, dir, nil, "--tree", dir)
	if code != 1 || !strings.Contains(stdout, "leak.txt:1: email") || !strings.Contains(stdout, "findings: 1") {
		t.Fatalf("dirty --tree: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, secret) {
		t.Fatalf("CLI output must not print matched value")
	}

	denyPath := filepath.Join(t.TempDir(), "deny.txt")
	if err := os.WriteFile(denyPath, []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runScanCLI(t, dir, nil, "--tree", cleanFile, "--deny-file", denyPath)
	if code != 1 || !strings.Contains(stdout, "deny-list entry 1") {
		t.Fatalf("--deny-file: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	code, stdout, stderr = runScanCLI(t, dir, []string{"SCAN_DENY_FILE=" + denyPath}, "--tree", cleanFile)
	if code != 1 || !strings.Contains(stdout, "deny-list entry 1") {
		t.Fatalf("SCAN_DENY_FILE: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestRepoScanCLIHistoryAndRange(t *testing.T) {
	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "a.txt")
	runGit(t, repoDir, "commit", "--no-gpg-sign", "-m", "chore: init")
	baseSHA := runGit(t, repoDir, "rev-parse", "HEAD")

	code, stdout, stderr := runScanCLI(t, repoDir, nil, "--history")
	if code != 0 || !strings.Contains(stdout, "findings: 0") {
		t.Fatalf("clean --history: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	if err := os.WriteFile(filepath.Join(repoDir, "b.txt"), []byte("private"+"@"+"corp.invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "b.txt")
	runGit(t, repoDir, "commit", "--no-gpg-sign", "-m", "chore: add email")

	code, stdout, stderr = runScanCLI(t, repoDir, nil, "--history", "--range", baseSHA+"..HEAD")
	if code != 1 || !strings.Contains(stdout, "[diff]:1: email") {
		t.Fatalf("dirty --history --range: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestRepoScanCLIUsageAndRuntimeErrors(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		args []string
	}{
		{"neither-mode", nil},
		{"both-modes", []string{"--tree", dir, "--history"}},
		{"range-without-history", []string{"--tree", dir, "--range", "HEAD~1..HEAD"}},
		{"missing-deny-file", []string{"--tree", dir, "--deny-file", filepath.Join(dir, "nope.txt")}},
		{"missing-tree-path", []string{"--tree", filepath.Join(dir, "missing")}},
		{"history-outside-git", []string{"--history"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runScanCLI(t, dir, nil, tc.args...)
			if code != 2 {
				t.Fatalf("%s: exit code = %d, want 2 (stdout=%q stderr=%q)", tc.name, code, stdout, stderr)
			}
		})
	}
}
