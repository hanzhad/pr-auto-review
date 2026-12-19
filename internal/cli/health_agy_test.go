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
	"github.com/hanzhad/pr-auto-review/internal/harness/agy"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func installFakeAgyInPATH(t *testing.T, exitCode int, stderrMsg string) {
	t.Helper()
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "agy")
	script := fmt.Sprintf("#!/bin/sh\nif [ -n %q ]; then\n  printf '%%s\\n' %q >&2\nfi\nprintf 'agy 1.2.0\\n'\nexit %d\n", stderrMsg, stderrMsg, exitCode)
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func resolveAgyIDForTest(t *testing.T, rawModel string) string {
	t.Helper()
	h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "")
	if err != nil {
		t.Fatalf("agy.New: %v", err)
	}
	rm, err := h.ResolveModel(rawModel)
	if err != nil {
		t.Fatalf("ResolveModel(%q): %v", rawModel, err)
	}
	return rm.ID
}

func TestRunHealthAgyHarness(t *testing.T) {
	oauthSecret := "health-agy-oauth-secret-len34xxxx12"
	yaTok := "ya" + "29." + strings.Repeat("Ef56_-", 5)
	envName := "AUTO_REVIEW_HEALTH_AGY_OAUTH"
	t.Setenv(envName, oauthSecret)

	t.Run("healthy-profile-effort-model-and-text-output", func(t *testing.T) {
		installFakeAgyInPATH(t, 0, "")
		dir := t.TempDir()
		rtDir := filepath.Join(dir, "rt")
		cfgPath := filepath.Join(dir, "config.yaml")
		cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      agy-oauth: %s
auth:
  agy-main:
    kind: agy
    token_secret: agy-oauth
defaults:
  harness: agy
  harness_auth: agy-main
  model: orchestrator:high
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
		if got.Profile != "agy-main" || got.Kind != "agy" || !strings.HasPrefix(got.Model, "orchestrator") || !got.OK || got.Faulted || got.Error != "" {
			t.Fatalf("unexpected healthy agy harness entry: %+v", got)
		}
		assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret)

		stdout.Reset()
		stderr.Reset()
		code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath}, &stdout, &stderr)
		if code != 0 || !strings.Contains(stdout.String(), "agy-main") || !strings.Contains(stdout.String(), "agy") || !strings.Contains(stdout.String(), "orchestrator") {
			t.Fatalf("health text output missing agy harness info: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
		}
		assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret)
	})

	t.Run("invalid-model-and-effort-rejected", func(t *testing.T) {
		installFakeAgyInPATH(t, 0, "")
		for _, badModel := range []string{"invalid-agy-model", "orchestrator:bogus"} {
			t.Run(badModel, func(t *testing.T) {
				dir := t.TempDir()
				rtDir := filepath.Join(dir, "rt")
				cfgPath := filepath.Join(dir, "config.yaml")
				cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
auth:
  agy-sub:
    kind: agy
defaults:
  harness: agy
  harness_auth: agy-sub
  model: %s
`, rtDir, badModel)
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
					t.Fatalf("expected invalid model failure for %q, got %+v", badModel, resp.Harnesses)
				}
			})
		}
	})

	t.Run("failing-probe-scrubs-secret", func(t *testing.T) {
		installFakeAgyInPATH(t, 1, fmt.Sprintf("probe failed oauth=%s ya=%s", oauthSecret, yaTok))
		dir := t.TempDir()
		rtDir := filepath.Join(dir, "rt")
		cfgPath := filepath.Join(dir, "config.yaml")
		cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      agy-oauth: %s
auth:
  agy-main:
    kind: agy
    token_secret: agy-oauth
defaults:
  harness: agy
  harness_auth: agy-main
  model: auto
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
		assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret, yaTok)
	})

	t.Run("latched-fault-reported-and-scrubbed", func(t *testing.T) {
		installFakeAgyInPATH(t, 0, "")
		dir := t.TempDir()
		rtDir := filepath.Join(dir, "rt")
		cfgPath := filepath.Join(dir, "config.yaml")
		cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
auth:
  agy-sub:
    kind: agy
defaults:
  harness: agy
  harness_auth: agy-sub
  model: auto
`, rtDir)
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		sc := secret.NewScrubber()
		sc.Add([]byte(oauthSecret))
		modelID := resolveAgyIDForTest(t, "auto")
		if err := harness.LatchFault(rtDir, "agy", modelID, "", "401 unauthorized: "+oauthSecret+" "+yaTok, sc); err != nil {
			t.Fatalf("LatchFault: %v", err)
		}
		if _, err := os.Stat(filepath.Join(rtDir, "faults", "agy.json")); err != nil {
			t.Fatalf("expected faults/agy.json to exist: %v", err)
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
		assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret, yaTok)
	})

	t.Run("latched-fault-with-token-secret", func(t *testing.T) {
		installFakeAgyInPATH(t, 0, "")
		rotatedSecret := "health-agy-oauth-rotated-len36xxxx12"
		modelID := resolveAgyIDForTest(t, "neon:low")

		t.Run("vps-file", func(t *testing.T) {
			dir := t.TempDir()
			rtDir := filepath.Join(dir, "rt")
			tokPath := filepath.Join(dir, "agy-oauth.tok")
			if err := os.WriteFile(tokPath, []byte(oauthSecret+"\n"), 0o600); err != nil {
				t.Fatalf("write agy-oauth.tok: %v", err)
			}
			cfgPath := filepath.Join(dir, "config.yaml")
			cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    files:
      agy-oauth: %q
auth:
  agy-main:
    kind: agy
    token_secret: agy-oauth
defaults:
  harness: agy
  harness_auth: agy-main
  model: neon:low
`, rtDir, tokPath)
			if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			vpsStore := secret.NewVPSStore(model.VPSConfig{Files: map[string]string{"agy-oauth": tokPath}}, io.Discard)
			credKey := harness.CredKey("agy-oauth", vpsStore)
			if err := harness.LatchFault(rtDir, "agy", modelID, credKey, "401 unauthorized: "+oauthSecret+" "+yaTok, vpsStore.Scrubber()); err != nil {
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
			assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret, yaTok)

			if err := os.WriteFile(tokPath, []byte(rotatedSecret+"\n"), 0o600); err != nil {
				t.Fatalf("rotate agy-oauth.tok: %v", err)
			}
			future := time.Now().Add(2 * time.Second)
			if err := os.Chtimes(tokPath, future, future); err != nil {
				t.Fatalf("chtimes agy-oauth.tok: %v", err)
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
			assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir}, oauthSecret, rotatedSecret, yaTok)
		})

		if runtime.GOOS == "linux" && secret.IsTmpfs("/dev/shm") {
			t.Run("tmpfs", func(t *testing.T) {
				shmDir, err := os.MkdirTemp("/dev/shm", "auto-review-agy-fault-*")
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
  agy-main:
    kind: agy
    token_secret: agy-oauth
defaults:
  harness: agy
  harness_auth: agy-main
  model: neon:low
`, rtDir)
				if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
					t.Fatalf("write config: %v", err)
				}

				ctx := context.Background()
				tmpStore, err := secret.NewTmpfsStore(rtDir)
				if err != nil {
					t.Fatalf("NewTmpfsStore: %v", err)
				}
				if err := tmpStore.Set(ctx, "agy-oauth", []byte(oauthSecret)); err != nil {
					t.Fatalf("tmpStore.Set(1): %v", err)
				}
				credKey := harness.CredKey("agy-oauth", tmpStore)
				if err := harness.LatchFault(rtDir, "agy", modelID, credKey, "401 unauthorized: "+oauthSecret+" "+yaTok, tmpStore.Scrubber()); err != nil {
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
				assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir, shmDir}, oauthSecret, yaTok)

				if err := tmpStore.Set(ctx, "agy-oauth", []byte(rotatedSecret)); err != nil {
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
				assertNoHarnessHealthLeak(t, stdout.String()+stderr.String(), []string{filepath.Dir(cfgPath), rtDir, shmDir}, oauthSecret, rotatedSecret, yaTok)
			})
		}
	})

	t.Run("multi-harness-claude-and-agy-coexist", func(t *testing.T) {
		installFakeClaudeInPATH(t, 0, "")
		installFakeAgyInPATH(t, 0, "")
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
  agy-sub:
    kind: agy
defaults:
  harness: claude-code
  harness_auth: claude-sub
  model: sonnet
repos:
  - repo: acme/web
    harness: agy
    harness_auth: agy-sub
    model: flash-lite:medium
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
		if len(resp.Harnesses) != 2 {
			t.Fatalf("expected 2 harness entries, got %+v", resp.Harnesses)
		}
		for _, item := range resp.Harnesses {
			if !item.OK || item.Faulted || item.Error != "" {
				t.Fatalf("expected healthy entry for %s, got %+v", item.Profile, item)
			}
		}
	})
}
