package main_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	assets "github.com/hanzhad/pr-auto-review"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

var testBinary string

func TestMain(m *testing.M) {
	if envBin := os.Getenv("AUTO_REVIEW_SMOKE_BIN"); envBin != "" {
		if !filepath.IsAbs(envBin) {
			fmt.Fprintf(os.Stderr, "AUTO_REVIEW_SMOKE_BIN must be an absolute path: %q\n", envBin)
			os.Exit(1)
		}
		info, err := os.Stat(envBin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "AUTO_REVIEW_SMOKE_BIN stat %q: %v\n", envBin, err)
			os.Exit(1)
		}
		if !info.Mode().IsRegular() {
			fmt.Fprintf(os.Stderr, "AUTO_REVIEW_SMOKE_BIN must be a regular file: %q (mode=%v)\n", envBin, info.Mode())
			os.Exit(1)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
			fmt.Fprintf(os.Stderr, "AUTO_REVIEW_SMOKE_BIN must be executable: %q (mode=%v)\n", envBin, info.Mode())
			os.Exit(1)
		}
		testBinary = envBin
		os.Exit(m.Run())
	}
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
				for _, tok := range []string{"auto-review", "version", "probe", "secret", "health"} {
					if !strings.Contains(combined, tok) {
						t.Errorf("--help output missing %q: %s", tok, combined)
					}
				}
				if strings.Contains(strings.ToLower(combined), "mcp") {
					t.Errorf("--help output must omit mcp: %s", combined)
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
		{
			name:     "mcp-removed-text",
			args:     []string{"mcp"},
			wantExit: 1,
			checkOut: func(t *testing.T, stdout, stderr string) {
				combined := stdout + stderr
				if !strings.Contains(combined, "unknown command: mcp") {
					t.Fatalf("mcp expected unknown command error, got stdout=%q stderr=%q", stdout, stderr)
				}
			},
		},
		{
			name:     "mcp-removed-json",
			args:     []string{"mcp", "--json"},
			wantExit: 1,
			checkOut: func(t *testing.T, stdout, stderr string) {
				var payload map[string]any
				if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
					t.Fatalf("mcp --json invalid JSON: %v (stdout=%q stderr=%q)", err, stdout, stderr)
				}
				ok, exists := payload["ok"].(bool)
				if !exists || ok {
					t.Fatalf("mcp --json expected ok=false, got %v", payload)
				}
				errMsg, _ := payload["error"].(string)
				if !strings.Contains(errMsg, "unknown command: mcp") {
					t.Fatalf("mcp --json expected unknown command error, got %v", payload)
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

func TestCLISecretAndHealthDispatch(t *testing.T) {
	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")
	envName := "AUTO_REVIEW_MAIN_TEST_PAT"
	envVal := "main-test-vps-env-secret-value-37xx"
	t.Setenv(envName, envVal)

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgBody := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      gh-pat: %s
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
`, rtDir, envName)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	runCmd := func(stdin string, args ...string) (int, string, string) {
		t.Helper()
		cmd := exec.Command(testBinary, args...)
		cmd.Stdin = strings.NewReader(stdin)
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

	// Default ram mode ignores secrets.vps env mapping.
	code, out, errOut := runCmd("", "health", "--config", cfgPath, "--json")
	if code != 0 {
		t.Fatalf("health --json failed (code=%d stdout=%q stderr=%q)", code, out, errOut)
	}
	if strings.Contains(out+errOut, envVal) {
		t.Fatalf("health leaked secret value")
	}
	if !strings.Contains(out, `"missing"`) {
		t.Fatalf("health default ram mode expected missing readiness, got %s", out)
	}

	// --vps-secrets overrides secrets.mode to vps.
	code, out, errOut = runCmd("", "health", "--vps-secrets", "--config", cfgPath, "--json")
	if code != 0 {
		t.Fatalf("health --vps-secrets --json failed (code=%d stdout=%q stderr=%q)", code, out, errOut)
	}
	if strings.Contains(out+errOut, envVal) {
		t.Fatalf("health --vps-secrets leaked secret value")
	}
	if !strings.Contains(out, `"vps_env"`) || !strings.Contains(out, `"present"`) {
		t.Fatalf("health --vps-secrets expected present vps_env readiness, got %s", out)
	}

	// secret set with --vps-secrets succeeds with overlay warning without leaking secret.
	overlayVal := "overlay-main-secret-value-exact-37xx"
	code, out, errOut = runCmd(overlayVal+"\n", "secret", "set", "gh-pat", "--vps-secrets", "--config", cfgPath, "--json")
	if code != 0 {
		t.Fatalf("secret set --vps-secrets failed (code=%d stdout=%q stderr=%q)", code, out, errOut)
	}
	if strings.Contains(out+errOut, overlayVal) || strings.TrimSpace(errOut) == "" {
		t.Fatalf("secret set --vps-secrets leaked secret or missed warning (out=%q err=%q)", out, errOut)
	}

	// Non-tmpfs host disk refusal for secret set in ram mode.
	if !secret.IsTmpfs(dir) {
		code, out, errOut = runCmd("refused-secret-123\n", "secret", "set", "gh-pat", "--config", cfgPath, "--json")
		if code == 0 {
			t.Fatalf("expected non-zero exit for non-tmpfs secret set (stdout=%q)", out)
		}
		if strings.Contains(out+errOut, "refused-secret-123") {
			t.Fatalf("secret set leaked value on error")
		}
	}

	// Linux tmpfs round-trip via subprocess CLI.
	if runtime.GOOS == "linux" && secret.IsTmpfs("/dev/shm") {
		shmDir, err := os.MkdirTemp("/dev/shm", "auto-review-main-test-*")
		if err != nil {
			t.Fatalf("MkdirTemp /dev/shm: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(shmDir) })

		shmRT := filepath.Join(shmDir, "rt")
		shmCfg := filepath.Join(dir, "shm-config.yaml")
		if err := os.WriteFile(shmCfg, []byte(fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", shmRT)), 0o600); err != nil {
			t.Fatalf("write shmCfg: %v", err)
		}
		code, out, errOut = runCmd("tmpfs-main-secret-123\r\n", "secret", "set", "gh-pat", "--config", shmCfg, "--json")
		if code != 0 || strings.Contains(out+errOut, "tmpfs-main-secret-123") {
			t.Fatalf("tmpfs secret set failed or leaked (code=%d out=%q err=%q)", code, out, errOut)
		}
		code, out, errOut = runCmd(`{"lin-key":"tmpfs-imported-123"}`, "secret", "import", "--format", "json", "--config", shmCfg, "--json")
		if code != 0 || strings.Contains(out+errOut, "tmpfs-imported-123") {
			t.Fatalf("tmpfs secret import failed or leaked (code=%d out=%q err=%q)", code, out, errOut)
		}
	}

	// Absence of secret get and secret export, plus scrubbed --json error envelopes.
	tok := "gh" + "p_" + strings.Repeat("Q1w2E3r4T5", 4)
	for _, args := range [][]string{
		{"secret", "get", "gh-pat", "--json"},
		{"secret", "export", "--json"},
		{"no-such-cmd-" + tok, "--json"},
	} {
		code, out, errOut = runCmd("", args...)
		if code == 0 {
			t.Fatalf("expected non-zero exit for %v", args)
		}
		var errPayload map[string]any
		if err := json.Unmarshal([]byte(out), &errPayload); err != nil {
			t.Fatalf("%v --json invalid JSON: %v (stdout=%q)", args, err, out)
		}
		if ok, exists := errPayload["ok"].(bool); !exists || ok {
			t.Fatalf("%v --json expected ok=false, got %v", args, errPayload)
		}
		if strings.Contains(out+errOut, tok) {
			t.Fatalf("%v leaked token in error output", args)
		}
	}
}

func TestAskPassEarlyDispatch(t *testing.T) {
	badConfig := filepath.Join(t.TempDir(), "missing", "config.yaml")
	badRuntime := filepath.Join(t.TempDir(), "missing", "runtime")

	runAskPass := func(fdEnv string, token string, args ...string) (int, string, string) {
		t.Helper()
		cmd := exec.Command(testBinary, args...)
		cmd.Env = append(os.Environ(),
			"AUTO_REVIEW_ASKPASS_FD="+fdEnv,
			"AUTO_REVIEW_CONFIG="+badConfig,
			"AUTO_REVIEW_RUNTIME_DIR="+badRuntime,
		)
		if token != "" {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe: %v", err)
			}
			if _, err := w.WriteString(token); err != nil {
				t.Fatalf("write askpass pipe: %v", err)
			}
			_ = w.Close()
			defer func() { _ = r.Close() }()
			cmd.ExtraFiles = []*os.File{r}
		}
		var stdoutBuf, stderrBuf strings.Builder
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		err := cmd.Run()
		if err == nil {
			return 0, stdoutBuf.String(), stderrBuf.String()
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("exec askpass failed: %v", err)
		}
		return exitErr.ExitCode(), stdoutBuf.String(), stderrBuf.String()
	}

	cases := []struct {
		name     string
		fdEnv    string
		token    string
		args     []string
		wantExit int
		wantOut  string
	}{
		{
			name:     "username-prompt-skips-config-and-fd",
			fdEnv:    "3",
			token:    "tok-early-dispatch-secret\n",
			args:     []string{"Username for 'https://example.com': "},
			wantExit: 0,
			wantOut:  "x-access-token\n",
		},
		{
			name:     "password-prompt-reads-fd3",
			fdEnv:    "3",
			token:    "tok-early-dispatch-secret\n",
			args:     []string{"Password for 'https://x-access-token@example.com': "},
			wantExit: 0,
			wantOut:  "tok-early-dispatch-secret\n",
		},
		{
			name:     "invalid-fd-number",
			fdEnv:    "not-a-fd",
			token:    "",
			args:     []string{"Password for 'https://example.com': "},
			wantExit: 1,
		},
		{
			name:     "reserved-fd-rejected",
			fdEnv:    "1",
			token:    "",
			args:     []string{"Password for 'https://example.com': "},
			wantExit: 1,
		},
		{
			name:     "missing-prompt-arg",
			fdEnv:    "3",
			token:    "tok-early-dispatch-secret\n",
			args:     nil,
			wantExit: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := runAskPass(tc.fdEnv, tc.token, tc.args...)
			if tc.wantExit == 0 && code != 0 {
				t.Fatalf("expected exit 0, got %d (stdout=%q stderr=%q)", code, out, errOut)
			}
			if tc.wantExit != 0 && code == 0 {
				t.Fatalf("expected non-zero exit, got 0 (stdout=%q)", out)
			}
			if tc.wantOut != "" && out != tc.wantOut {
				t.Fatalf("stdout = %q, want %q", out, tc.wantOut)
			}
		})
	}
}

func TestCLICheckAndForgeHealthDispatch(t *testing.T) {
	const (
		headSHA = "2222222222222222222222222222222222222222"
		oldSHA  = "1111111111111111111111111111111111111111"
	)
	tok := "gh" + "p_" + strings.Repeat("MainChk77C", 4)
	envName := "AUTO_REVIEW_MAIN_CHECK_PAT"
	t.Setenv(envName, tok)

	cleanBody, err := prompt.FormatReviewWithMark("ok", headSHA, model.Verdict{Kind: model.VerdictClean}, 1700000001)
	if err != nil {
		t.Fatalf("FormatReviewWithMark clean: %v", err)
	}
	findingsBody, err := prompt.FormatReviewWithMark("issues", headSHA, model.Verdict{Kind: model.VerdictFindings, Findings: 3}, 1700000002)
	if err != nil {
		t.Fatalf("FormatReviewWithMark findings: %v", err)
	}
	staleBody, err := prompt.FormatReviewWithMark("stale", oldSHA, model.Verdict{Kind: model.VerdictClean}, 1700000000)
	if err != nil {
		t.Fatalf("FormatReviewWithMark stale: %v", err)
	}

	var mode atomic.Value
	mode.Store("")
	var userStatus atomic.Int64
	userStatus.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		curMode, _ := mode.Load().(string)
		switch r.URL.Path {
		case "/user":
			st := int(userStatus.Load())
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
			}
		case "/repos/acme/api":
			_, _ = w.Write([]byte(`{"full_name":"acme/api"}`))
		case "/repos/acme/api/pulls/7":
			if curMode == "error" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"number": 7,
				"title": "Main check PR",
				"body": "",
				"draft": false,
				"updated_at": "2026-03-01T12:00:00Z",
				"user": {"login": "dev", "type": "User"},
				"head": {"sha": %q, "ref": "feat/main-check"},
				"base": {"ref": "v2"},
				"labels": [],
				"assignees": []
			}`, headSHA)))
		case "/repos/acme/api/pulls/7/reviews":
			switch curMode {
			case "clean":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":1,"user":{"login":"alice"},"commit_id":%q,"state":"APPROVED","body":%q,"submitted_at":"2026-03-01T12:01:00Z"}]`, headSHA, cleanBody)))
			case "forged":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":2,"user":{"login":"mallory"},"commit_id":%q,"state":"COMMENTED","body":%q,"submitted_at":"2026-03-01T12:01:00Z"}]`, headSHA, cleanBody)))
			case "stale":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":3,"user":{"login":"alice"},"commit_id":%q,"state":"APPROVED","body":%q,"submitted_at":"2026-03-01T11:00:00Z"}]`, oldSHA, staleBody)))
			case "findings":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":4,"user":{"login":"alice"},"commit_id":%q,"state":"REQUEST_CHANGES","body":%q,"submitted_at":"2026-03-01T12:01:00Z"}]`, headSHA, findingsBody)))
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgBody := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      gh-pat: %s
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
    base_url: %q
defaults:
  forge: github
  forge_auth: pat
repos:
  - repo: acme/api
`, rtDir, envName, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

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

	if code, out, errOut := runCmd("--help"); code != 0 || !strings.Contains(out+errOut, "check") {
		t.Fatalf("--help missing check command: code=%d out=%q err=%q", code, out, errOut)
	}

	cases := []struct {
		mode         string
		wantExit     int
		wantReviewed bool
		wantStale    bool
		wantFindings int
	}{
		{"clean", 0, true, false, 0},
		{"forged", 2, false, false, 0},
		{"stale", 2, false, true, 0},
		{"findings", 3, true, false, 3},
	}

	for _, tc := range cases {
		mode.Store(tc.mode)
		for _, jsonFlag := range []string{"--json", "--json=true"} {
			code, out, errOut := runCmd("check", "acme/api", "7", "--vps-secrets", "--config", cfgPath, jsonFlag)
			if code != tc.wantExit {
				t.Fatalf("check %s (%s) exit = %d, want %d (out=%q err=%q)", tc.mode, jsonFlag, code, tc.wantExit, out, errOut)
			}
			var payload struct {
				OK       bool `json:"ok"`
				Reviewed bool `json:"reviewed"`
				Stale    bool `json:"stale"`
				Findings int  `json:"findings"`
			}
			if err := json.Unmarshal([]byte(out), &payload); err != nil {
				t.Fatalf("check %s (%s) invalid JSON %q: %v", tc.mode, jsonFlag, out, err)
			}
			if !payload.OK || payload.Reviewed != tc.wantReviewed || payload.Stale != tc.wantStale || payload.Findings != tc.wantFindings {
				t.Fatalf("check %s (%s) unexpected payload: %+v", tc.mode, jsonFlag, payload)
			}
			if strings.Contains(out+errOut, tok) {
				t.Fatalf("check %s leaked token", tc.mode)
			}
		}

		code, out, errOut := runCmd("check", "acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json=false")
		if code != tc.wantExit {
			t.Fatalf("check %s (--json=false) exit = %d, want %d (out=%q err=%q)", tc.mode, code, tc.wantExit, out, errOut)
		}
		if strings.TrimSpace(out) == "" || strings.HasPrefix(strings.TrimSpace(out), "{") {
			t.Fatalf("check %s (--json=false) expected text output, got %q", tc.mode, out)
		}
	}

	mode.Store("error")
	code, out, errOut := runCmd("check", "acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json")
	if code != 1 {
		t.Fatalf("check error exit = %d, want 1 (out=%q err=%q)", code, out, errOut)
	}
	var errPayload map[string]any
	if err := json.Unmarshal([]byte(out), &errPayload); err != nil {
		t.Fatalf("check error invalid JSON %q: %v", out, err)
	}
	if ok, exists := errPayload["ok"].(bool); !exists || ok {
		t.Fatalf("check error expected ok=false, got %v", errPayload)
	}
	if strings.Contains(out+errOut, tok) {
		t.Fatal("check error leaked token")
	}

	// Subprocess health probes configured Forge profiles.
	userStatus.Store(http.StatusOK)
	code, out, errOut = runCmd("health", "--vps-secrets", "--config", cfgPath, "--json")
	if code != 0 {
		t.Fatalf("health --json exit = %d, want 0 (out=%q err=%q)", code, out, errOut)
	}
	var hp struct {
		OK     bool `json:"ok"`
		Forges []struct {
			Profile string `json:"profile"`
			Kind    string `json:"kind"`
			OK      bool   `json:"ok"`
			Login   string `json:"login"`
			Error   string `json:"error"`
		} `json:"forges"`
	}
	if err := json.Unmarshal([]byte(out), &hp); err != nil {
		t.Fatalf("health invalid JSON %q: %v", out, err)
	}
	if !hp.OK || len(hp.Forges) != 1 || hp.Forges[0].Profile != "pat" || !hp.Forges[0].OK || hp.Forges[0].Login != "alice" {
		t.Fatalf("unexpected health forge probe payload: %+v", hp)
	}
	if strings.Contains(out+errOut, tok) {
		t.Fatal("health leaked token")
	}

	userStatus.Store(http.StatusUnauthorized)
	code, out, errOut = runCmd("health", "--vps-secrets", "--config", cfgPath, "--json")
	if code != 0 {
		t.Fatalf("health --json on upstream 401 exit = %d, want 0 (out=%q err=%q)", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &hp); err != nil {
		t.Fatalf("health failing invalid JSON %q: %v", out, err)
	}
	if len(hp.Forges) != 1 || hp.Forges[0].OK || strings.TrimSpace(hp.Forges[0].Error) == "" {
		t.Fatalf("expected failing forge probe with error: %+v", hp)
	}
	if strings.Contains(out+errOut, tok) {
		t.Fatal("health failing probe leaked token")
	}
}
