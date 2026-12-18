package main_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	assets "github.com/hanzhad/pr-auto-review"
)

var testBinary string

func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "auto-review-test-*")
	if err != nil {
		panic(err)
	}
	bin := filepath.Join(tmpDir, "auto-review")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(tmpDir)
		panic("go build cmd/auto-review failed: " + err.Error() + "\n" + string(out))
	}
	testBinary = bin
	code := m.Run()
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

func TestAssetsEmbedded(t *testing.T) {
	expectedPrompts := []string{
		"prompt/budget.md",
		"prompt/guidance.md",
		"prompt/history.md",
		"prompt/plan.md",
		"prompt/reading.md",
		"prompt/task.md",
	}

	matches, err := fs.Glob(assets.PromptFS, "prompt/*.md")
	if err != nil {
		t.Fatalf("glob prompt/*.md: %v", err)
	}
	if len(matches) != len(expectedPrompts) {
		t.Fatalf("expected %d prompt templates, got %d (%v)", len(expectedPrompts), len(matches), matches)
	}

	for _, name := range expectedPrompts {
		data, err := fs.ReadFile(assets.PromptFS, name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		if len(strings.TrimSpace(string(data))) == 0 {
			t.Fatalf("embedded %s is empty", name)
		}
	}

	profile := string(assets.SandboxProfile)
	if len(strings.TrimSpace(profile)) == 0 {
		t.Fatal("assets.SandboxProfile is empty")
	}
	if !strings.Contains(profile, "(version 1)") || !strings.Contains(profile, "(deny file-write*)") {
		t.Fatalf("assets.SandboxProfile missing expected sandbox rules")
	}
}

func TestCLIHelpVersionAndProbe(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantExit int
		checkOut func(t *testing.T, stdout, stderr string)
	}{
		{
			name:     "help",
			args:     []string{"--help"},
			wantExit: 0,
			checkOut: func(t *testing.T, stdout, stderr string) {
				combined := stdout + stderr
				for _, tok := range []string{"auto-review", "version", "probe"} {
					if !strings.Contains(combined, tok) {
						t.Errorf("--help output missing %q: %s", tok, combined)
					}
				}
			},
		},
		{
			name:     "version",
			args:     []string{"version"},
			wantExit: 0,
			checkOut: func(t *testing.T, stdout, stderr string) {
				if strings.TrimSpace(stdout) == "" {
					t.Fatalf("version stdout must be non-empty (stderr=%q)", stderr)
				}
			},
		},
		{
			name:     "probe",
			args:     []string{"probe"},
			wantExit: 0,
			checkOut: func(t *testing.T, stdout, stderr string) {
				if strings.TrimSpace(stdout) == "" {
					t.Fatalf("probe stdout must be non-empty (stderr=%q)", stderr)
				}
			},
		},
		{
			name:     "probe-json",
			args:     []string{"probe", "--json"},
			wantExit: 0,
			checkOut: func(t *testing.T, stdout, stderr string) {
				var payload map[string]any
				if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
					t.Fatalf("probe --json invalid JSON: %v (stdout=%q stderr=%q)", err, stdout, stderr)
				}
				ok, exists := payload["ok"].(bool)
				if !exists || !ok {
					t.Fatalf("probe --json expected ok=true, got %v", payload)
				}
			},
		},
		{
			name:     "unknown-command-json",
			args:     []string{"no-such-subcommand", "--json"},
			wantExit: 1,
			checkOut: func(t *testing.T, stdout, stderr string) {
				var payload map[string]any
				if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
					t.Fatalf("unknown command --json invalid JSON: %v (stdout=%q stderr=%q)", err, stdout, stderr)
				}
				ok, exists := payload["ok"].(bool)
				if !exists || ok {
					t.Fatalf("unknown command --json expected ok=false, got %v", payload)
				}
				errMsg, _ := payload["error"].(string)
				if strings.TrimSpace(errMsg) == "" {
					t.Fatalf("unknown command --json expected non-empty error: %v", payload)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(testBinary, tc.args...)
			var stdoutBuf, stderrBuf strings.Builder
			cmd.Stdout = &stdoutBuf
			cmd.Stderr = &stderrBuf
			err := cmd.Run()

			exitCode := 0
			if err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("run %v failed unexpectedly: %v", tc.args, err)
				}
				exitCode = exitErr.ExitCode()
			}

			if tc.wantExit == 0 && exitCode != 0 {
				t.Fatalf("expected exit 0 for %v, got %d (stdout=%q stderr=%q)", tc.args, exitCode, stdoutBuf.String(), stderrBuf.String())
			}
			if tc.wantExit != 0 && exitCode == 0 {
				t.Fatalf("expected non-zero exit for %v, got 0 (stdout=%q)", tc.args, stdoutBuf.String())
			}
			tc.checkOut(t, stdoutBuf.String(), stderrBuf.String())
		})
	}
}

func TestCLIRepoDispatch(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")

	runCmd := func(args ...string) (int, string, string) {
		t.Helper()
		cmd := exec.Command(testBinary, args...)
		var stdoutBuf, stderrBuf strings.Builder
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		err := cmd.Run()
		if err == nil {
			return 0, stdoutBuf.String(), stderrBuf.String()
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("exec %v failed: %v", args, err)
		}
		return exitErr.ExitCode(), stdoutBuf.String(), stderrBuf.String()
	}

	assertOK := func(args ...string) map[string]any {
		t.Helper()
		code, out, errOut := runCmd(args...)
		if code != 0 {
			t.Fatalf("command %v failed (code=%d stdout=%q stderr=%q)", args, code, out, errOut)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(out), &payload); err != nil {
			t.Fatalf("command %v invalid JSON: %v (stdout=%q)", args, err, out)
		}
		if ok, _ := payload["ok"].(bool); !ok {
			t.Fatalf("command %v expected ok=true, got %v", args, payload)
		}
		return payload
	}

	assertOK("repo", "add", "acme/api", "--no-verify", "--config", cfgPath, "--json")
	assertOK("repo", "pause", "acme/api", "--reason", "freeze", "--config", cfgPath, "--json")
	listPayload := assertOK("repo", "list", "--config", cfgPath, "--json")
	reposRaw, _ := json.Marshal(listPayload["repos"])
	if !strings.Contains(string(reposRaw), "acme/api") || !strings.Contains(string(reposRaw), "freeze") {
		t.Fatalf("repo list --json missing expected repo state: %s", reposRaw)
	}
	assertOK("repo", "resume", "acme/api", "--config", cfgPath, "--json")

	code, out, _ := runCmd("repo", "unknown-subcmd", "--json")
	if code == 0 {
		t.Fatalf("expected non-zero exit for unknown repo subcommand")
	}
	var errPayload map[string]any
	if err := json.Unmarshal([]byte(out), &errPayload); err != nil {
		t.Fatalf("repo error --json invalid JSON: %v (stdout=%q)", err, out)
	}
	if ok, exists := errPayload["ok"].(bool); !exists || ok {
		t.Fatalf("repo error --json expected ok=false, got %v", errPayload)
	}
}
