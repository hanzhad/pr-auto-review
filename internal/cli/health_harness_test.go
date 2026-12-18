package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/harness"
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

func assertNoHarnessHealthLeak(t *testing.T, cfgPath, rawOut string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec != "" && strings.Contains(rawOut, sec) {
			t.Fatalf("output leaked raw secret")
		}
	}
	sanitized := strings.ReplaceAll(rawOut, filepath.Dir(cfgPath), "<tmpdir>")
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
		assertNoHarnessHealthLeak(t, cfgPath, stdout.String()+stderr.String(), oauthSecret)

		stdout.Reset()
		stderr.Reset()
		code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath}, &stdout, &stderr)
		if code != 0 || !strings.Contains(stdout.String(), "claude-main") || !strings.Contains(stdout.String(), "sonnet") {
			t.Fatalf("health text output missing harness info: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
		}
		assertNoHarnessHealthLeak(t, cfgPath, stdout.String()+stderr.String(), oauthSecret)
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
		assertNoHarnessHealthLeak(t, cfgPath, stdout.String()+stderr.String(), oauthSecret, skTok)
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
		assertNoHarnessHealthLeak(t, cfgPath, stdout.String()+stderr.String(), oauthSecret, skTok)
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
}
