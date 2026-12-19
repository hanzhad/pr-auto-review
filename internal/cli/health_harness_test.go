package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type harnessHealthPayload struct {
	Profile string `json:"profile"`
	Kind    string `json:"kind"`
	Model   string `json:"model"`
	OK      bool   `json:"ok"`
	Faulted bool   `json:"faulted"`
	Error   string `json:"error"`
}

type runHealthHarnessesResp struct {
	OK        bool                   `json:"ok"`
	Mode      string                 `json:"mode"`
	Harnesses []harnessHealthPayload `json:"harnesses"`
}

func installFakeClaudeInPATH(t *testing.T, exitCode int, stderrMsg string) {
	t.Helper()
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "claude")
	script := fmt.Sprintf("#!/bin/sh\nif [ -n %q ]; then\n  printf '%%s\\n' %q >&2\nfi\nprintf '2.1.0 (Claude Code)\\n'\nexit %d\n", stderrMsg, stderrMsg, exitCode)
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func assertNoHarnessHealthLeak(t *testing.T, rawOut string, stripPaths []string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec != "" && strings.Contains(rawOut, sec) {
			t.Fatalf("output leaked raw secret")
		}
	}
	sanitized := rawOut
	for _, p := range stripPaths {
		if p != "" {
			sanitized = strings.ReplaceAll(sanitized, p, "<tmpdir>")
		}
	}
	assertOutputNoSecretLeak(t, sanitized, secrets...)
}

func TestRunHealthHarnessProbeModelAndFault(t *testing.T) {
	oauthSecret := "health-claude-oauth-secret-len37xxx12"
	skTok := "sk-" + "ant-" + "api03-" + strings.Repeat("Cd34_-", 4)
	envName := "AUTO_REVIEW_HEALTH_CLAUDE_OAUTH"
	t.Setenv(envName, oauthSecret)

	t.Run("healthy-profile-and-text-output", func(t *testing.T) {
		installFakeClaudeInPATH(t, 0, "")
		dir := t.TempDir()
		rtDir := filepath.Join(dir, "rt")
		cfgPath := filepath.Join(dir, "config.yaml")
		cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      claude-oauth: %s
auth:
  claude-main:
    kind: claude-code
    token_secret: claude-oauth
defaults:
  harness: claude-code
  harness_auth: claude-main
  model: sonnet
`, rtDir, envName)
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
		}
		var resp runHealthHarnessesResp
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("decode health JSON: %v (raw=%q)", err, stdout.String())
		}
		if !resp.OK || len(resp.Harnesses) != 1 {
			t.Fatalf("expected 1 harness health item, got %+v", resp)
		}
		got := resp.Harnesses[0]
		if got.Profile != "claude-main" || got.Kind != "claude-code" || got.Model != "sonnet" || !got.OK || got.Faulted || got.Error != "" {
			t.Fatalf("unexpected healthy harness entry: %+v", got)
		}
		assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret)

		stdout.Reset()
		stderr.Reset()
		code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath}, &stdout, &stderr)
		if code != 0 || !strings.Contains(stdout.String(), "claude-main") || !strings.Contains(stdout.String(), "sonnet") {
			t.Fatalf("health text output missing harness info: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
		}
		assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret)
	})

	t.Run("invalid-model-rejected", func(t *testing.T) {
		installFakeClaudeInPATH(t, 0, "")
		dir := t.TempDir()
		rtDir := filepath.Join(dir, "rt")
		cfgPath := filepath.Join(dir, "config.yaml")
		cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
auth:
  claude-sub:
    kind: claude-code
defaults:
  harness: claude-code
  harness_auth: claude-sub
  model: invalid-model
`, rtDir)
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := cli.RunHealth([]string{"--config", cfgPath, "--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
		}
		var resp runHealthHarnessesResp
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("decode health JSON: %v", err)
		}
		if len(resp.Harnesses) != 1 || resp.Harnesses[0].OK || resp.Harnesses[0].Faulted || strings.TrimSpace(resp.Harnesses[0].Error) == "" {
			t.Fatalf("expected invalid model failure in harnesses, got %+v", resp.Harnesses)
		}
	})

	t.Run("failing-probe-scrubs-secret", func(t *testing.T) {
		installFakeClaudeInPATH(t, 1, fmt.Sprintf("probe failed oauth=%s key=%s", oauthSecret, skTok))
		dir := t.TempDir()
		rtDir := filepath.Join(dir, "rt")
		cfgPath := filepath.Join(dir, "config.yaml")
		cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      claude-oauth: %s
auth:
  claude-main:
    kind: claude-code
    token_secret: claude-oauth
defaults:
  harness: claude-code
  harness_auth: claude-main
  model: sonnet
`, rtDir, envName)
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
		}
		var resp runHealthHarnessesResp
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("decode health JSON: %v", err)
		}
		if len(resp.Harnesses) != 1 || resp.Harnesses[0].OK || strings.TrimSpace(resp.Harnesses[0].Error) == "" {
			t.Fatalf("expected probe failure in harnesses, got %+v", resp.Harnesses)
		}
		assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret, skTok)
	})

	t.Run("latched-fault-reported-and-scrubbed", func(t *testing.T) {
		installFakeClaudeInPATH(t, 0, "")
		dir := t.TempDir()
		rtDir := filepath.Join(dir, "rt")
		cfgPath := filepath.Join(dir, "config.yaml")
		cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
auth:
  claude-sub:
    kind: claude-code
defaults:
  harness: claude-code
  harness_auth: claude-sub
  model: sonnet
`, rtDir)
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		sc := secret.NewScrubber()
		sc.Add([]byte(oauthSecret))
		if err := harness.LatchFault(rtDir, "claude-code", "sonnet", "", "401 unauthorized: "+oauthSecret+" "+skTok, sc); err != nil {
			t.Fatalf("LatchFault: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := cli.RunHealth([]string{"--config", cfgPath, "--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
		}
		var resp runHealthHarnessesResp
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("decode health JSON: %v", err)
		}
		if len(resp.Harnesses) != 1 {
			t.Fatalf("expected 1 harness entry, got %+v", resp.Harnesses)
		}
		got := resp.Harnesses[0]
		if got.OK || !got.Faulted || strings.TrimSpace(got.Error) == "" {
			t.Fatalf("expected latched fault reported as ok=false faulted=true, got %+v", got)
		}
		assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret, skTok)
	})

	t.Run("symlink-fault-file-fails-safely", func(t *testing.T) {
		installFakeClaudeInPATH(t, 0, "")
		dir := t.TempDir()
		rtDir := filepath.Join(dir, "rt")
		faultsDir := filepath.Join(rtDir, "faults")
		if err := os.MkdirAll(faultsDir, 0o700); err != nil {
			t.Fatalf("mkdir faults: %v", err)
		}
		target := filepath.Join(dir, "target.json")
		if err := os.WriteFile(target, []byte(`{"harness":"claude-code","model":"sonnet","cred_key":"","reason":"x"}`), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		if err := os.Symlink(target, filepath.Join(faultsDir, "claude-code.json")); err != nil {
			t.Fatalf("symlink fault file: %v", err)
		}
		cfgPath := filepath.Join(dir, "config.yaml")
		cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
auth:
  claude-sub:
    kind: claude-code
defaults:
  harness: claude-code
  harness_auth: claude-sub
  model: sonnet
`, rtDir)
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := cli.RunHealth([]string{"--config", cfgPath, "--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
		}
		var resp runHealthHarnessesResp
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("decode health JSON: %v", err)
		}
		if len(resp.Harnesses) != 1 || resp.Harnesses[0].OK || strings.TrimSpace(resp.Harnesses[0].Error) == "" {
			t.Fatalf("expected symlink fault check error in harnesses, got %+v", resp.Harnesses)
		}
	})

	t.Run("latched-fault-with-token-secret", func(t *testing.T) {
		installFakeClaudeInPATH(t, 0, "")
		rotatedSecret := "health-claude-oauth-rotated-len39xxxx12"

		t.Run("vps-file", func(t *testing.T) {
			dir := t.TempDir()
			rtDir := filepath.Join(dir, "rt")
			tokPath := filepath.Join(dir, "oauth.tok")
			if err := os.WriteFile(tokPath, []byte(oauthSecret+"\n"), 0o600); err != nil {
				t.Fatalf("write oauth.tok: %v", err)
			}
			cfgPath := filepath.Join(dir, "config.yaml")
			cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    files:
      claude-oauth: %q
auth:
  claude-main:
    kind: claude-code
    token_secret: claude-oauth
defaults:
  harness: claude-code
  harness_auth: claude-main
  model: sonnet
`, rtDir, tokPath)
			if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			vpsStore := secret.NewVPSStore(model.VPSConfig{Files: map[string]string{"claude-oauth": tokPath}}, io.Discard)
			credKey := harness.CredKey("claude-oauth", vpsStore)
			if err := harness.LatchFault(rtDir, "claude-code", "sonnet", credKey, "401 unauthorized: "+oauthSecret+" "+skTok, vpsStore.Scrubber()); err != nil {
				t.Fatalf("LatchFault: %v", err)
			}

			var stdout, stderr bytes.Buffer
			code := cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
			}
			var resp runHealthHarnessesResp
			if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
				t.Fatalf("decode health JSON: %v", err)
			}
			if len(resp.Harnesses) != 1 || resp.Harnesses[0].OK || !resp.Harnesses[0].Faulted {
				t.Fatalf("expected faulted=true ok=false with vps_file token_secret, got %+v", resp.Harnesses)
			}
			assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret, skTok)

			// Rotating vps_file content/mtime changes CredKey so the stale fault clears automatically.
			if err := os.WriteFile(tokPath, []byte(rotatedSecret+"\n"), 0o600); err != nil {
				t.Fatalf("rotate oauth.tok: %v", err)
			}
			future := time.Now().Add(2 * time.Second)
			if err := os.Chtimes(tokPath, future, future); err != nil {
				t.Fatalf("chtimes oauth.tok: %v", err)
			}
			stdout.Reset()
			stderr.Reset()
			code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("health --json after rotation failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
			}
			var respAfter runHealthHarnessesResp
			if err := json.Unmarshal(stdout.Bytes(), &respAfter); err != nil {
				t.Fatalf("decode health JSON after rotation: %v", err)
			}
			if len(respAfter.Harnesses) != 1 || !respAfter.Harnesses[0].OK || respAfter.Harnesses[0].Faulted || respAfter.Harnesses[0].Error != "" {
				t.Fatalf("expected stale fault cleared after vps_file rotation, got %+v", respAfter.Harnesses)
			}
			assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret, rotatedSecret, skTok)
		})

		if runtime.GOOS == "linux" && secret.IsTmpfs("/dev/shm") {
			t.Run("tmpfs", func(t *testing.T) {
				shmDir, err := os.MkdirTemp("/dev/shm", "auto-review-health-fault-*")
				if err != nil {
					t.Fatalf("MkdirTemp /dev/shm: %v", err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(shmDir) })

				dir := t.TempDir()
				rtDir := filepath.Join(shmDir, "rt")
				cfgPath := filepath.Join(dir, "config.yaml")
				cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
auth:
  claude-main:
    kind: claude-code
    token_secret: claude-oauth
defaults:
  harness: claude-code
  harness_auth: claude-main
  model: sonnet
`, rtDir)
				if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
					t.Fatalf("write config: %v", err)
				}

				ctx := context.Background()
				tmpStore, err := secret.NewTmpfsStore(rtDir)
				if err != nil {
					t.Fatalf("NewTmpfsStore: %v", err)
				}
				if err := tmpStore.Set(ctx, "claude-oauth", []byte(oauthSecret)); err != nil {
					t.Fatalf("tmpStore.Set(1): %v", err)
				}
				if tmpStore.Generation("claude-oauth") < 1 {
					t.Fatalf("expected Generation >= 1, got %d", tmpStore.Generation("claude-oauth"))
				}

				credKey := harness.CredKey("claude-oauth", tmpStore)
				if err := harness.LatchFault(rtDir, "claude-code", "sonnet", credKey, "401 unauthorized: "+oauthSecret+" "+skTok, tmpStore.Scrubber()); err != nil {
					t.Fatalf("LatchFault: %v", err)
				}

				var stdout, stderr bytes.Buffer
				code := cli.RunHealth([]string{"--config", cfgPath, "--json"}, &stdout, &stderr)
				if code != 0 {
					t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
				}
				var resp runHealthHarnessesResp
				if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
					t.Fatalf("decode health JSON: %v", err)
				}
				if len(resp.Harnesses) != 1 || resp.Harnesses[0].OK || !resp.Harnesses[0].Faulted {
					t.Fatalf("expected faulted=true ok=false across fresh TmpfsStore, got %+v", resp.Harnesses)
				}
				assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir, shmDir}, oauthSecret, skTok)

				// Rotating the tmpfs secret updates CredKey so RunHealth reports healthy again.
				if err := tmpStore.Set(ctx, "claude-oauth", []byte(rotatedSecret)); err != nil {
					t.Fatalf("tmpStore.Set(2): %v", err)
				}
				stdout.Reset()
				stderr.Reset()
				code = cli.RunHealth([]string{"--config", cfgPath, "--json"}, &stdout, &stderr)
				if code != 0 {
					t.Fatalf("health --json after rotation failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
				}
				var respAfter runHealthHarnessesResp
				if err := json.Unmarshal(stdout.Bytes(), &respAfter); err != nil {
					t.Fatalf("decode health JSON after rotation: %v", err)
				}
				if len(respAfter.Harnesses) != 1 || !respAfter.Harnesses[0].OK || respAfter.Harnesses[0].Faulted || respAfter.Harnesses[0].Error != "" {
					t.Fatalf("expected stale fault cleared after tmpfs rotation, got %+v", respAfter.Harnesses)
				}
				assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir, shmDir}, oauthSecret, rotatedSecret, skTok)
			})
		}
	})
}
