package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
)

type runnerFunc func(context.Context, sandbox.RunRequest) (sandbox.RunResult, error)

func (f runnerFunc) Run(ctx context.Context, req sandbox.RunRequest) (sandbox.RunResult, error) {
	return f(ctx, req)
}

var _ sandbox.Runner = runnerFunc(sandbox.Run)

func setupHostBwrapIfNeeded(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		return
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return
	}
	binDir := t.TempDir()
	bwrapPath := filepath.Join(binDir, "bwrap")
	script := "#!/bin/sh\nwhile [ \"$#\" -gt 0 ]; do\n  if [ \"$1\" = \"--\" ]; then shift; break; fi\n  shift\ndone\nexec \"$@\"\n"
	if err := os.WriteFile(bwrapPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bwrap: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRunEnvSeedHarvestAndContainerAttrs(t *testing.T) {
	setupHostBwrapIfNeeded(t)
	ctx := context.Background()

	strippedVars := []string{
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_TOKEN",
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"GH_TOKEN",
		"GITHUB_TOKEN",
		"GH_ENTERPRISE_TOKEN",
		"LINEAR_API_KEY",
		"CUSTOM_HOST_SECRET",
	}
	for _, k := range strippedVars {
		t.Setenv(k, "host-leak-"+k)
	}

	base := t.TempDir()
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatalf("chmod base: %v", err)
	}
	srcDir := filepath.Join(base, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	matRoot := filepath.Join(base, "mat-root")
	matDir, matCleanup, err := sandbox.PrepareMaterial(srcDir, matRoot)
	if err != nil {
		t.Fatalf("PrepareMaterial: %v", err)
	}
	defer func() { _ = matCleanup() }()

	homeDir := filepath.Join(base, "rv-home")
	script := `set -eu
printf 'HOME=%s\n' "$HOME"
printf 'TMPDIR=%s\n' "$TMPDIR"
printf 'PWD=%s\n' "$(pwd)"
printf 'EXTRA_VAR=%s\n' "${EXTRA_VAR-UNSET}"
for k in ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN CLAUDE_CODE_OAUTH_TOKEN GEMINI_API_KEY GOOGLE_API_KEY GH_TOKEN GITHUB_TOKEN GH_ENTERPRISE_TOKEN LINEAR_API_KEY CUSTOM_HOST_SECRET; do
  eval "v=\${$k-UNSET}"
  printf 'ENV_%s=%s\n' "$k" "$v"
done
printf 'HOME_PERM=%s\n' "$(stat -c '%a' "$HOME" 2>/dev/null || stat -f '%Lp' "$HOME")"
printf 'TMP_PERM=%s\n' "$(stat -c '%a' "$TMPDIR" 2>/dev/null || stat -f '%Lp' "$TMPDIR")"
printf 'SEED_MODE=%s\n' "$(stat -c '%a' "$HOME/.gemini/antigravity-cli/settings.json" 2>/dev/null || stat -f '%Lp' "$HOME/.gemini/antigravity-cli/settings.json")"
printf 'DEF_MODE=%s\n' "$(stat -c '%a' "$HOME/nested/default.txt" 2>/dev/null || stat -f '%Lp' "$HOME/nested/default.txt")"
printf 'SEED_BODY=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/settings.json")"
mkdir -p "$HOME/out"
printf 'fresh-token' > "$HOME/out/small.txt"
head -c 70000 /dev/zero | tr '\0' 'A' > "$HOME/out/big.bin"
ln -s /etc/passwd "$HOME/out/symlink.txt"
if [ -r /proc/self/status ]; then
  grep -E '^(Uid|Gid|Groups|CapEff):' /proc/self/status
  read -r pid _ _ _ pgrp _ < "/proc/$$/stat"
  if [ "$pid" = "$pgrp" ]; then printf 'PGID_OK=true\n'; fi
fi
`
	res, err := sandbox.Run(ctx, sandbox.RunRequest{
		WorkDir:     matDir,
		MaterialDir: matDir,
		HomeDir:     homeDir,
		Binary:      "/bin/sh",
		Args:        []string{"-c", script},
		ExtraEnv:    []string{"EXTRA_VAR=ok-42"},
		StripEnv:    []string{"CUSTOM_HOST_SECRET"},
		SeedFiles: map[string]sandbox.SeedFile{
			".gemini/antigravity-cli/settings.json": {
				RelPath: ".gemini/antigravity-cli/settings.json",
				Content: []byte(`{"toolPermission":"request-review"}`),
				Mode:    0o600,
			},
			"nested/default.txt": {
				RelPath: "nested/default.txt",
				Content: []byte("hello"),
			},
		},
		HarvestFiles: []string{"out/small.txt", "out/big.bin", "out/missing.txt", "out/symlink.txt"},
	})
	if err != nil {
		t.Fatalf("sandbox.Run failed: %v (stdout=%q stderr=%q)", err, string(res.Stdout), string(res.Stderr))
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}

	out := string(res.Stdout)
	wantLines := []string{
		"HOME=" + homeDir,
		"TMPDIR=" + filepath.Join(homeDir, "tmp"),
		"PWD=" + matDir,
		"EXTRA_VAR=ok-42",
		"HOME_PERM=700",
		"TMP_PERM=700",
		"SEED_MODE=600",
		"DEF_MODE=600",
		`SEED_BODY={"toolPermission":"request-review"}`,
	}
	for _, k := range strippedVars {
		wantLines = append(wantLines, "ENV_"+k+"=UNSET")
	}
	if runtime.GOOS == "linux" {
		wantLines = append(wantLines, "PGID_OK=true")
	}
	if os.Geteuid() == 0 && runtime.GOOS == "linux" {
		wantLines = append(wantLines,
			"Uid:\t10002\t10002\t10002\t10002",
			"Gid:\t10002\t10002\t10002\t10002",
			"Groups:\t",
			"CapEff:\t0000000000000000",
		)
	}
	for _, line := range wantLines {
		if !strings.Contains(out, line) {
			t.Fatalf("stdout missing %q:\n%s", line, out)
		}
	}

	if got := string(res.Harvested["out/small.txt"]); got != "fresh-token" {
		t.Fatalf("harvested small.txt = %q, want %q", got, "fresh-token")
	}
	if got := res.Harvested["out/big.bin"]; len(got) != 65536 || !bytes.Equal(got, bytes.Repeat([]byte("A"), 65536)) {
		t.Fatalf("harvested big.bin len = %d, want 65536 bytes of 'A'", len(got))
	}
	if _, ok := res.Harvested["out/missing.txt"]; ok {
		t.Fatal("missing harvest file should not appear in Harvested")
	}
	if _, ok := res.Harvested["out/symlink.txt"]; ok {
		t.Fatal("symlink harvest file must not be harvested")
	}
	if _, err := os.Lstat(homeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("HomeDir %q still exists after sandbox.Run (err=%v)", homeDir, err)
	}
}

func TestRunCustomHarvestCapAndNonZeroExit(t *testing.T) {
	setupHostBwrapIfNeeded(t)
	ctx := context.Background()

	base := t.TempDir()
	_ = os.Chmod(base, 0o755)
	workDir := filepath.Join(base, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	homeDir := filepath.Join(base, "home")

	res, err := sandbox.Run(ctx, sandbox.RunRequest{
		WorkDir:         workDir,
		MaterialDir:     workDir,
		HomeDir:         homeDir,
		Binary:          "/bin/sh",
		Args:            []string{"-c", "head -c 512 /dev/zero | tr '\\0' 'B' > \"$HOME/tok\"; printf 'out-line\\n'; printf 'err-line\\n' >&2; exit 2"},
		HarvestFiles:    []string{"tok"},
		HarvestMaxBytes: 128,
	})
	if err == nil {
		t.Fatal("expected non-nil error for exit code 2")
	}
	if res.ExitCode != 2 {
		t.Fatalf("ExitCode = %d, want 2", res.ExitCode)
	}
	if !strings.Contains(string(res.Stdout), "out-line") || !strings.Contains(string(res.Stderr), "err-line") {
		t.Fatalf("expected stdout/stderr captured on non-zero exit: out=%q err=%q", string(res.Stdout), string(res.Stderr))
	}
	if len(res.Harvested["tok"]) != 128 {
		t.Fatalf("harvested tok len = %d, want 128", len(res.Harvested["tok"]))
	}
	if _, statErr := os.Lstat(homeDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("HomeDir %q not removed on non-zero exit (err=%v)", homeDir, statErr)
	}
}

func TestRunTimeoutKillsProcessGroup(t *testing.T) {
	setupHostBwrapIfNeeded(t)

	base := t.TempDir()
	_ = os.Chmod(base, 0o755)
	workDir := filepath.Join(base, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	homeDir := filepath.Join(base, "home-timeout")

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	start := time.Now()
	res, err := sandbox.Run(ctx, sandbox.RunRequest{
		WorkDir:     workDir,
		MaterialDir: workDir,
		HomeDir:     homeDir,
		Binary:      "/bin/sh",
		Args:        []string{"-c", "sleep 30 &\ncpid=$!\nprintf 'CHILD_PID=%s\\n' \"$cpid\"\nwait \"$cpid\"\n"},
	})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded error, got %v (elapsed=%s)", err, elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("sandbox.Run took %s to cancel process group", elapsed)
	}

	for _, line := range strings.Split(string(res.Stdout), "\n") {
		if pidStr, ok := strings.CutPrefix(strings.TrimSpace(line), "CHILD_PID="); ok {
			pid, convErr := strconv.Atoi(pidStr)
			if convErr == nil && pid > 0 {
				deadline := time.Now().Add(500 * time.Millisecond)
				for time.Now().Before(deadline) {
					if killErr := syscall.Kill(pid, 0); errors.Is(killErr, syscall.ESRCH) {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if killErr := syscall.Kill(pid, 0); !errors.Is(killErr, syscall.ESRCH) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Fatalf("grandchild pid %d survived process-group SIGKILL (kill -0 err=%v)", pid, killErr)
				}
			}
		}
	}

	if _, statErr := os.Lstat(homeDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("HomeDir %q still exists after timeout (err=%v)", homeDir, statErr)
	}
}

func TestRunPerimeterRejections(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	_ = os.Chmod(base, 0o755)

	if os.Geteuid() != 0 {
		t.Setenv("PATH", t.TempDir())
		workDir := filepath.Join(base, "work")
		_ = os.MkdirAll(workDir, 0o755)
		_, err := sandbox.Run(ctx, sandbox.RunRequest{
			WorkDir:     workDir,
			MaterialDir: workDir,
			HomeDir:     filepath.Join(base, "home"),
			Binary:      "/bin/sh",
			Args:        []string{"-c", "echo hi"},
		})
		if !errors.Is(err, model.ErrPerimeterFailed) && !errors.Is(err, exec.ErrNotFound) {
			t.Fatalf("expected ErrPerimeterFailed/ErrNotFound without bwrap, got %v", err)
		}
		return
	}

	linkHome := filepath.Join(base, "link-home")
	realHome := filepath.Join(base, "real-home")
	if err := os.MkdirAll(realHome, 0o700); err != nil {
		t.Fatalf("mkdir realHome: %v", err)
	}
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	_, err := sandbox.Run(ctx, sandbox.RunRequest{
		WorkDir:     base,
		MaterialDir: base,
		HomeDir:     linkHome,
		Binary:      "/bin/sh",
		Args:        []string{"-c", fmt.Sprintf("echo %d", 1)},
	})
	if err == nil {
		t.Fatal("expected symlink HomeDir to be rejected")
	}
}
