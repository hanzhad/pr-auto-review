package claudecode_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/claudecode"
	"github.com/hanzhad/pr-auto-review/internal/harness/harnesstest"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func writeProbeHelperScript(t *testing.T, dir, name, capturePath string, exitCode int, stdoutMsg, stderrMsg string) string {
	t.Helper()
	binPath := filepath.Join(dir, name)
	script := fmt.Sprintf(`#!/bin/sh
if [ -n %q ]; then
  {
    printf 'ARGS=%%s\n' "$*"
    printf 'ANTHROPIC_API_KEY=%%s\n' "${ANTHROPIC_API_KEY-UNSET}"
    printf 'ANTHROPIC_AUTH_TOKEN=%%s\n' "${ANTHROPIC_AUTH_TOKEN-UNSET}"
    printf 'CLAUDE_CODE_OAUTH_TOKEN=%%s\n' "${CLAUDE_CODE_OAUTH_TOKEN-UNSET}"
  } > %q
fi
if [ -n %q ]; then
  printf '%%s\n' %q
fi
if [ -n %q ]; then
  printf '%%s\n' %q >&2
fi
exit %d
`, capturePath, capturePath, stdoutMsg, stdoutMsg, stderrMsg, stderrMsg, exitCode)
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write helper script %s: %v", binPath, err)
	}
	return binPath
}

func TestNewAndMetadata(t *testing.T) {
	store := secret.NewMemoryStore()

	if _, err := claudecode.New(model.AuthProfile{Kind: "agy"}, store, ""); err == nil {
		t.Fatal("New with kind=agy expected error")
	}
	if _, err := claudecode.New(model.AuthProfile{Kind: "claude-code", TokenSecret: "claude-oauth"}, nil, ""); err == nil {
		t.Fatal("New with nil store and TokenSecret expected error")
	}

	h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, store, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var _ harness.Harness = h

	if got := h.Name(); got != "claude-code" {
		t.Fatalf("Name() = %q, want claude-code", got)
	}
	if aliases := h.Aliases(); !slices.Contains(aliases, "claude") {
		t.Fatalf("Aliases() = %v, expected to include \"claude\"", aliases)
	}
	wantModels := []string{"sonnet", "opus", "haiku"}
	if got := h.Models(); !slices.Equal(got, wantModels) {
		t.Fatalf("Models() = %v, want %v", got, wantModels)
	}
	if got := h.DefaultModel(); got != "sonnet" {
		t.Fatalf("DefaultModel() = %q, want sonnet", got)
	}
}

func TestResolveModel(t *testing.T) {
	h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, secret.NewMemoryStore(), "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	cases := []struct {
		raw     string
		want    harness.ResolvedModel
		wantErr bool
	}{
		{raw: "", want: harness.ResolvedModel{Alias: "sonnet", ID: "sonnet"}},
		{raw: "sonnet", want: harness.ResolvedModel{Alias: "sonnet", ID: "sonnet"}},
		{raw: "opus", want: harness.ResolvedModel{Alias: "opus", ID: "opus"}},
		{raw: "haiku", want: harness.ResolvedModel{Alias: "haiku", ID: "haiku"}},
		{raw: "claude-opus-5", want: harness.ResolvedModel{Alias: "claude-opus-5", ID: "claude-opus-5"}},
		{raw: "custom-model-v1", want: harness.ResolvedModel{Alias: "custom-model-v1", ID: "custom-model-v1"}},
		{raw: "--bad-flag", wantErr: true},
		{raw: "-m", wantErr: true},
		{raw: "model\tname", wantErr: true},
		{raw: "model\x00name", wantErr: true},
		{raw: strings.Repeat("a", harness.MaxModelIDLength+1), wantErr: true},
		{raw: "sonnet:high", wantErr: true},
		{raw: "opus:low", wantErr: true},
		{raw: "sonnet --effort high", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("model=%q", tc.raw), func(t *testing.T) {
			got, err := h.ResolveModel(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ResolveModel(%q) = %+v, expected error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveModel(%q) error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("ResolveModel(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestProbeEnvScrubbingAndOAuthInjection(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ANTHROPIC_API_KEY", "host-anthropic-api-key-should-be-stripped")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "host-anthropic-auth-token-should-be-stripped")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "host-oauth-token-should-not-leak")

	t.Run("no-token-secret-strips-all-anthropic-and-oauth-env", func(t *testing.T) {
		dir := t.TempDir()
		capture := filepath.Join(dir, "capture.txt")
		bin := writeProbeHelperScript(t, dir, "fake-claude", capture, 0, "2.1.0 (Claude Code)", "")

		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, secret.NewMemoryStore(), bin)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := h.Probe(ctx); err != nil {
			t.Fatalf("Probe: %v", err)
		}
		raw, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read capture: %v", err)
		}
		out := string(raw)
		for _, wantLine := range []string{
			"ARGS=--version",
			"ANTHROPIC_API_KEY=UNSET",
			"ANTHROPIC_AUTH_TOKEN=UNSET",
			"CLAUDE_CODE_OAUTH_TOKEN=UNSET",
		} {
			if !strings.Contains(out, wantLine) {
				t.Fatalf("capture missing %q:\n%s", wantLine, out)
			}
		}
	})

	t.Run("configured-token-secret-injects-oauth-only", func(t *testing.T) {
		dir := t.TempDir()
		capture := filepath.Join(dir, "capture.txt")
		bin := writeProbeHelperScript(t, dir, "fake-claude", capture, 0, "2.1.0 (Claude Code)", "")

		oauthSecret := "claude-oauth-store-secret-" + strings.Repeat("Q7", 8)
		store := secret.NewMemoryStore()
		if err := store.Set(ctx, "claude-oauth", []byte(oauthSecret)); err != nil {
			t.Fatalf("store.Set: %v", err)
		}

		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code", TokenSecret: "claude-oauth"}, store, bin)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := h.Probe(ctx); err != nil {
			t.Fatalf("Probe: %v", err)
		}
		raw, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read capture: %v", err)
		}
		out := string(raw)
		for _, wantLine := range []string{
			"ARGS=--version",
			"ANTHROPIC_API_KEY=UNSET",
			"ANTHROPIC_AUTH_TOKEN=UNSET",
			"CLAUDE_CODE_OAUTH_TOKEN=" + oauthSecret,
		} {
			if !strings.Contains(out, wantLine) {
				t.Fatalf("capture missing %q:\n%s", wantLine, out)
			}
		}
	})

	t.Run("configured-token-secret-missing-in-store-errors", func(t *testing.T) {
		dir := t.TempDir()
		bin := writeProbeHelperScript(t, dir, "fake-claude", "", 0, "2.1.0", "")
		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code", TokenSecret: "missing-oauth"}, secret.NewMemoryStore(), bin)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := h.Probe(ctx); err == nil {
			t.Fatal("Probe with missing configured secret expected error")
		} else if !errors.Is(err, model.ErrSecretNotFound) {
			t.Fatalf("Probe error = %v, expected wrapping ErrSecretNotFound", err)
		}
	})

	t.Run("lookpath-default-binary", func(t *testing.T) {
		binDir := t.TempDir()
		capture := filepath.Join(binDir, "capture.txt")
		writeProbeHelperScript(t, binDir, "claude", capture, 0, "2.1.0", "")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, secret.NewMemoryStore(), "")
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := h.Probe(ctx); err != nil {
			t.Fatalf("Probe via LookPath: %v", err)
		}
		if _, err := os.Stat(capture); err != nil {
			t.Fatalf("expected fake claude in PATH to execute: %v", err)
		}
	})
}

func TestProbeErrorsAndScrubbing(t *testing.T) {
	ctx := context.Background()

	t.Run("missing-binary", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "no-such-claude")
		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, secret.NewMemoryStore(), missing)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := h.Probe(ctx); err == nil {
			t.Fatal("Probe with missing binary expected error")
		}
	})

	t.Run("nonzero-exit-scrubs-secrets", func(t *testing.T) {
		dir := t.TempDir()
		oauthSecret := "probe-leak-oauth-secret-" + strings.Repeat("Z9", 8)
		skTok := "sk-" + "ant-" + "api03-" + strings.Repeat("Xy78_-", 4)
		store := secret.NewMemoryStore()
		if err := store.Set(ctx, "claude-oauth", []byte(oauthSecret)); err != nil {
			t.Fatalf("store.Set: %v", err)
		}

		bin := writeProbeHelperScript(
			t, dir, "fake-claude", "", 1,
			"",
			fmt.Sprintf("auth failed: oauth=%s api=%s", oauthSecret, skTok),
		)
		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code", TokenSecret: "claude-oauth"}, store, bin)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		err = h.Probe(ctx)
		if err == nil {
			t.Fatal("Probe with failing binary expected error")
		}
		msg := err.Error()
		if strings.Contains(msg, oauthSecret) || strings.Contains(msg, skTok) {
			t.Fatalf("Probe error leaked secret: %q", msg)
		}
	})

	t.Run("canceled-context", func(t *testing.T) {
		dir := t.TempDir()
		bin := writeProbeHelperScript(t, dir, "fake-claude", "", 0, "2.1.0", "")
		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, secret.NewMemoryStore(), bin)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := h.Probe(cctx); err == nil {
			t.Fatal("Probe with canceled context expected error")
		}
	})
}

func TestClaudeCodeContractExpectations(t *testing.T) {
	h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, secret.NewMemoryStore(), "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if h.Name() != "claude-code" || len(h.Aliases()) == 0 || !slices.Contains(h.Models(), h.DefaultModel()) {
		t.Fatalf("unexpected metadata: name=%q aliases=%v def=%q", h.Name(), h.Aliases(), h.DefaultModel())
	}
	def, err := h.ResolveModel("")
	if err != nil || def.ID == "" {
		t.Fatalf("ResolveModel(\"\") = %+v, err=%v", def, err)
	}
	if _, err := h.ResolveModel("--bad-flag"); err == nil {
		t.Fatal("ResolveModel(--bad-flag) expected error")
	}
	for _, tc := range []struct {
		text string
		want model.VerdictKind
	}{
		{"**No findings.** — ok", model.VerdictClean},
		{"**2 findings.** — two issues", model.VerdictFindings},
		{"**Skipped — low-risk paths only.**", model.VerdictSkippedLowRisk},
		{"**Skipped — generated files only.**", model.VerdictSkippedGenerated},
		{"unstructured", model.VerdictMalformed},
	} {
		if got := h.ParseVerdict(tc.text); got.Kind != tc.want {
			t.Fatalf("ParseVerdict(%q).Kind = %q, want %q", tc.text, got.Kind, tc.want)
		}
	}
}

func TestClaudeCodeHarnessContract(t *testing.T) {
	oauthSec := "claude-contract-oauth-" + strings.Repeat("C7", 8)

	harnesstest.RunContract(t, harnesstest.ContractConfig{
		Name:            "claude-code",
		ExpectedAliases: []string{"claude"},
		DefaultModel:    "sonnet",
		InvalidModel:    "--bad-flag",
		NewAdapter: func(t *testing.T, r sandbox.Runner, store secret.Store) harness.Harness {
			if err := store.Set(context.Background(), "claude-oauth", []byte(oauthSec)); err != nil {
				t.Fatalf("store.Set: %v", err)
			}
			h, err := claudecode.New(model.AuthProfile{Kind: "claude-code", TokenSecret: "claude-oauth"}, store, "", r)
			if err != nil {
				t.Fatalf("claudecode.New: %v", err)
			}
			return h
		},
		SeedSuccess: func(s *harnesstest.StubRunner) {
			s.SetExec(sandbox.RunResult{
				Stdout: []byte(`{"type":"result","subtype":"success","is_error":false,"result":"**No findings.** — clean\n","total_cost_usd":0.02,"usage":{"output_tokens":120}}`),
			}, nil)
		},
		SeedAuthFault: func(s *harnesstest.StubRunner) {
			s.SetExec(sandbox.RunResult{
				Stdout:   []byte(fmt.Sprintf(`{"type":"result","is_error":true,"api_error_status":401,"result":"unauthorized %s"}`, oauthSec)),
				Stderr:   []byte("token=" + oauthSec),
				ExitCode: 1,
			}, errors.New("exit status 1"))
		},
		ExpectedExtraEnv:      []string{"CLAUDE_CODE_OAUTH_TOKEN=" + oauthSec},
		ExpectedStripEnv:      []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "GITHUB_TOKEN", "LINEAR_API_KEY"},
		ExpectedArgSubstrings: []string{"--model", "sonnet", "--output-format", "json"},
		SecretValues:          []string{oauthSec},
		ExpectCost:            true,
	})
}
