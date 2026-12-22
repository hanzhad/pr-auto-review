package agy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/agy"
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
    printf 'GEMINI_API_KEY=%%s\n' "${GEMINI_API_KEY-UNSET}"
    printf 'GOOGLE_API_KEY=%%s\n' "${GOOGLE_API_KEY-UNSET}"
    printf 'GH_TOKEN=%%s\n' "${GH_TOKEN-UNSET}"
    printf 'GITHUB_TOKEN=%%s\n' "${GITHUB_TOKEN-UNSET}"
    printf 'GH_ENTERPRISE_TOKEN=%%s\n' "${GH_ENTERPRISE_TOKEN-UNSET}"
    printf 'LINEAR_API_KEY=%%s\n' "${LINEAR_API_KEY-UNSET}"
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

	if _, err := agy.New(model.AuthProfile{Kind: "claude-code"}, store, ""); err == nil {
		t.Fatal("New with kind=claude-code expected error")
	}
	if _, err := agy.New(model.AuthProfile{Kind: ""}, store, ""); err == nil {
		t.Fatal("New with empty kind expected error")
	}
	if _, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, nil, ""); err == nil {
		t.Fatal("New with nil store and TokenSecret expected error")
	}

	h, err := agy.New(model.AuthProfile{Kind: "agy"}, store, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var _ harness.Harness = h

	if got := h.Name(); got != "agy" {
		t.Fatalf("Name() = %q, want agy", got)
	}
	if aliases := h.Aliases(); !slices.Contains(aliases, "antigravity") {
		t.Fatalf("Aliases() = %v, expected to include \"antigravity\"", aliases)
	}

	models := h.Models()
	wantCatalog := []string{
		"auto",
		"flash",
		"flash-low",
		"flash-high",
		"flash-lite",
		"flash-3.8",
		"flash-3.8-low",
		"flash-3.8-high",
		"hydrogen",
		"hydrogen-low",
		"hydrogen-medium",
		"hydrogen-xhigh",
		"neon",
		"neon-low",
		"neon-medium",
		"neon-xhigh",
		"carbon",
		"carbon-low",
		"carbon-medium",
		"pro",
		"argon",
		"argon-low",
		"argon-high",
		"orchestrator",
		"orchestrator-argon",
		"orchestrator-neon",
		"sonnet",
		"opus",
	}
	for _, m := range wantCatalog {
		if !slices.Contains(models, m) {
			t.Fatalf("Models() missing %q: %v", m, models)
		}
		if _, err := h.ResolveModel(m); err != nil {
			t.Fatalf("ResolveModel(%q) from Models() failed: %v", m, err)
		}
	}

	def := h.DefaultModel()
	if def != "auto" {
		t.Fatalf("DefaultModel() = %q, want auto", def)
	}
	if !slices.Contains(models, def) {
		t.Fatalf("DefaultModel() %q not present in Models() %v", def, models)
	}
}

func TestResolveModel(t *testing.T) {
	h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	catalogCases := []struct {
		raw       string
		wantAlias string
	}{
		{raw: "", wantAlias: "auto"},
		{raw: "auto", wantAlias: "auto"},
		{raw: "flash", wantAlias: "flash"},
		{raw: "flash-low", wantAlias: "flash-low"},
		{raw: "flash-high", wantAlias: "flash-high"},
		{raw: "flash-lite", wantAlias: "flash-lite"},
		{raw: "flash-3.8", wantAlias: "flash-3.8"},
		{raw: "flash-3.8-low", wantAlias: "flash-3.8-low"},
		{raw: "flash-3.8-high", wantAlias: "flash-3.8-high"},
		{raw: "hydrogen", wantAlias: "hydrogen"},
		{raw: "hydrogen-low", wantAlias: "hydrogen-low"},
		{raw: "hydrogen-medium", wantAlias: "hydrogen-medium"},
		{raw: "hydrogen-xhigh", wantAlias: "hydrogen-xhigh"},
		{raw: "neon", wantAlias: "neon"},
		{raw: "neon-low", wantAlias: "neon-low"},
		{raw: "neon-medium", wantAlias: "neon-medium"},
		{raw: "neon-xhigh", wantAlias: "neon-xhigh"},
		{raw: "carbon", wantAlias: "carbon"},
		{raw: "carbon-low", wantAlias: "carbon-low"},
		{raw: "carbon-medium", wantAlias: "carbon-medium"},
		{raw: "pro", wantAlias: "pro"},
		{raw: "argon", wantAlias: "argon"},
		{raw: "argon-low", wantAlias: "argon-low"},
		{raw: "argon-high", wantAlias: "argon-high"},
		{raw: "orchestrator", wantAlias: "orchestrator"},
		{raw: "orchestrator-argon", wantAlias: "orchestrator-argon"},
		{raw: "orchestrator-neon", wantAlias: "orchestrator-neon"},
		{raw: "sonnet", wantAlias: "sonnet"},
		{raw: "opus", wantAlias: "opus"},
		// Prefix and backend model ID variants per SPEC.md §4.4.
		{raw: "gemini-4-hydrogen"},
		{raw: "gemini-4-neon"},
		{raw: "gemini-4-carbon"},
		{raw: "gemini-4-argon"},
		{raw: "gemini-3.8-flash"},
		{raw: "gemini-pro-orchestrator"},
		{raw: "gemini-pro-orchestrator-argon"},
		{raw: "gemini-pro-orchestrator-neon"},
	}

	for _, tc := range catalogCases {
		t.Run(fmt.Sprintf("catalog=%q", tc.raw), func(t *testing.T) {
			got, err := h.ResolveModel(tc.raw)
			if err != nil {
				t.Fatalf("ResolveModel(%q) error: %v", tc.raw, err)
			}
			if got.Alias == "" || got.ID == "" {
				t.Fatalf("ResolveModel(%q) = %+v, want non-empty Alias and ID", tc.raw, got)
			}
			if tc.wantAlias != "" && got.Alias != tc.wantAlias {
				t.Fatalf("ResolveModel(%q).Alias = %q, want %q", tc.raw, got.Alias, tc.wantAlias)
			}
			if got.Effort != "" {
				t.Fatalf("ResolveModel(%q).Effort = %q, want empty", tc.raw, got.Effort)
			}
		})
	}

	effortCases := []struct {
		raw             string
		wantBase        string
		wantEffort      string
		requireExplicit bool
	}{
		{raw: "orchestrator:low", wantBase: "orchestrator", wantEffort: "low", requireExplicit: true},
		{raw: "orchestrator:medium", wantBase: "orchestrator", wantEffort: "medium", requireExplicit: true},
		{raw: "orchestrator:high", wantBase: "orchestrator", wantEffort: "high", requireExplicit: true},
		{raw: "orchestrator:max", wantBase: "orchestrator", wantEffort: "max", requireExplicit: true},
		{raw: "orchestrator-argon:low", wantBase: "orchestrator-argon", wantEffort: "low", requireExplicit: true},
		{raw: "orchestrator-neon:high", wantBase: "orchestrator-neon", wantEffort: "high", requireExplicit: true},
		{raw: "auto:high", wantBase: "auto", wantEffort: "high"},
		{raw: "flash:low", wantBase: "flash", wantEffort: "low"},
		{raw: "flash-lite:medium", wantBase: "flash-lite", wantEffort: "medium"},
		{raw: "flash-3.8:low", wantBase: "flash-3.8", wantEffort: "low"},
		{raw: "hydrogen:low", wantBase: "hydrogen", wantEffort: "low"},
		{raw: "neon:high", wantBase: "neon", wantEffort: "high"},
		{raw: "carbon:medium", wantBase: "carbon", wantEffort: "medium"},
		{raw: "pro:high", wantBase: "pro", wantEffort: "high"},
		{raw: "argon:low", wantBase: "argon", wantEffort: "low"},
	}

	for _, tc := range effortCases {
		t.Run(fmt.Sprintf("effort=%q", tc.raw), func(t *testing.T) {
			got, err := h.ResolveModel(tc.raw)
			if err != nil {
				t.Fatalf("ResolveModel(%q) error: %v", tc.raw, err)
			}
			if got.Alias == "" || got.ID == "" {
				t.Fatalf("ResolveModel(%q) = %+v, want non-empty Alias and ID", tc.raw, got)
			}
			if !strings.HasPrefix(got.Alias, tc.wantBase) {
				t.Fatalf("ResolveModel(%q).Alias = %q, expected prefix %q", tc.raw, got.Alias, tc.wantBase)
			}
			if tc.requireExplicit {
				if got.Effort != tc.wantEffort {
					t.Fatalf("ResolveModel(%q).Effort = %q, want %q", tc.raw, got.Effort, tc.wantEffort)
				}
			} else if got.Effort != tc.wantEffort && !strings.HasSuffix(got.ID, "-"+tc.wantEffort) {
				t.Fatalf("ResolveModel(%q) = %+v, expected Effort %q or ID suffix -%s", tc.raw, got, tc.wantEffort, tc.wantEffort)
			}
		})
	}

	passThroughCases := []struct {
		raw        string
		wantID     string
		wantEffort string
	}{
		{raw: "helium", wantID: "helium"},
		{raw: "gemini-5-helium", wantID: "gemini-5-helium"},
		{raw: "helium:high", wantID: "helium", wantEffort: "high"},
	}
	for _, tc := range passThroughCases {
		t.Run(fmt.Sprintf("passthrough=%q", tc.raw), func(t *testing.T) {
			got, err := h.ResolveModel(tc.raw)
			if err != nil {
				t.Fatalf("ResolveModel(%q) unexpected error: %v", tc.raw, err)
			}
			if got.ID != tc.wantID {
				t.Fatalf("ResolveModel(%q).ID = %q, want %q", tc.raw, got.ID, tc.wantID)
			}
			if got.Effort != tc.wantEffort {
				t.Fatalf("ResolveModel(%q).Effort = %q, want %q", tc.raw, got.Effort, tc.wantEffort)
			}
		})
	}

	invalidCases := []string{
		"--bad-flag",
		"-m",
		"model\tname",
		"model\x00name",
		strings.Repeat("a", harness.MaxModelIDLength+1),
		"auto:",
		":high",
		"orchestrator:bogus",
		"flash:invalid",
		"hydrogen:extreme",
		"neon:fast",
		"auto:high:extra",
		"flash --effort high",
	}
	for _, raw := range invalidCases {
		t.Run(fmt.Sprintf("invalid=%q", raw), func(t *testing.T) {
			got, err := h.ResolveModel(raw)
			if err == nil {
				t.Fatalf("ResolveModel(%q) = %+v, expected error", raw, got)
			}
		})
	}
}

func TestProbeEnvScrubbingAndOAuth(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ANTHROPIC_API_KEY", "host-anthropic-api-key-should-be-stripped")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "host-anthropic-auth-token-should-be-stripped")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "host-claude-oauth-should-be-stripped")
	t.Setenv("GEMINI_API_KEY", "host-gemini-api-key-should-be-stripped")
	t.Setenv("GOOGLE_API_KEY", "host-google-api-key-should-be-stripped")
	t.Setenv("GH_TOKEN", "host-gh-token-should-be-stripped")
	t.Setenv("GITHUB_TOKEN", "host-github-token-should-be-stripped")
	t.Setenv("GH_ENTERPRISE_TOKEN", "host-ghe-token-should-be-stripped")
	t.Setenv("LINEAR_API_KEY", "host-linear-key-should-be-stripped")

	expectedUnset := []string{
		"ARGS=--version",
		"ANTHROPIC_API_KEY=UNSET",
		"ANTHROPIC_AUTH_TOKEN=UNSET",
		"CLAUDE_CODE_OAUTH_TOKEN=UNSET",
		"GEMINI_API_KEY=UNSET",
		"GOOGLE_API_KEY=UNSET",
		"GH_TOKEN=UNSET",
		"GITHUB_TOKEN=UNSET",
		"GH_ENTERPRISE_TOKEN=UNSET",
		"LINEAR_API_KEY=UNSET",
	}

	t.Run("no-token-secret-strips-sensitive-env", func(t *testing.T) {
		dir := t.TempDir()
		capture := filepath.Join(dir, "capture.txt")
		bin := writeProbeHelperScript(t, dir, "fake-agy", capture, 0, "agy 1.2.0", "")

		h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), bin)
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
		for _, wantLine := range expectedUnset {
			if !strings.Contains(out, wantLine) {
				t.Fatalf("capture missing %q:\n%s", wantLine, out)
			}
		}
	})

	t.Run("configured-token-secret-present-succeeds", func(t *testing.T) {
		dir := t.TempDir()
		capture := filepath.Join(dir, "capture.txt")
		bin := writeProbeHelperScript(t, dir, "fake-agy", capture, 0, "agy 1.2.0", "")

		oauthSecret := "agy-oauth-store-secret-" + strings.Repeat("Q7", 8)
		store := secret.NewMemoryStore()
		if err := store.Set(ctx, "agy-oauth", []byte(oauthSecret)); err != nil {
			t.Fatalf("store.Set: %v", err)
		}

		h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, store, bin)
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
		for _, wantLine := range expectedUnset {
			if !strings.Contains(out, wantLine) {
				t.Fatalf("capture missing %q:\n%s", wantLine, out)
			}
		}
	})

	t.Run("configured-token-secret-missing-in-store-errors", func(t *testing.T) {
		dir := t.TempDir()
		bin := writeProbeHelperScript(t, dir, "fake-agy", "", 0, "agy 1.2.0", "")
		h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "missing-agy-oauth"}, secret.NewMemoryStore(), bin)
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
		writeProbeHelperScript(t, binDir, "agy", capture, 0, "agy 1.2.0", "")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "")
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := h.Probe(ctx); err != nil {
			t.Fatalf("Probe via LookPath: %v", err)
		}
		if _, err := os.Stat(capture); err != nil {
			t.Fatalf("expected fake agy in PATH to execute: %v", err)
		}
	})
}

func TestProbeErrorsAndScrubbing(t *testing.T) {
	ctx := context.Background()

	t.Run("missing-binary", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "no-such-agy")
		h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), missing)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := h.Probe(ctx); err == nil {
			t.Fatal("Probe with missing binary expected error")
		}
	})

	t.Run("nonzero-exit-scrubs-secrets", func(t *testing.T) {
		dir := t.TempDir()
		oauthSecret := "probe-leak-agy-oauth-secret-" + strings.Repeat("Z9", 8)
		yaTok := "ya" + "29." + strings.Repeat("Ab12_-", 5)
		skTok := "sk-" + "ant-" + "api03-" + strings.Repeat("Xy78_-", 4)
		store := secret.NewMemoryStore()
		if err := store.Set(ctx, "agy-oauth", []byte(oauthSecret)); err != nil {
			t.Fatalf("store.Set: %v", err)
		}

		bin := writeProbeHelperScript(
			t, dir, "fake-agy", "", 1,
			"",
			fmt.Sprintf("auth failed: oauth=%s ya=%s sk=%s", oauthSecret, yaTok, skTok),
		)
		h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, store, bin)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		err = h.Probe(ctx)
		if err == nil {
			t.Fatal("Probe with failing binary expected error")
		}
		msg := err.Error()
		if strings.Contains(msg, oauthSecret) || strings.Contains(msg, yaTok) || strings.Contains(msg, skTok) {
			t.Fatalf("Probe error leaked secret: %q", msg)
		}
	})

	t.Run("canceled-context", func(t *testing.T) {
		dir := t.TempDir()
		bin := writeProbeHelperScript(t, dir, "fake-agy", "", 0, "agy 1.2.0", "")
		h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), bin)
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

func TestAgyContractExpectations(t *testing.T) {
	h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if h.Name() != "agy" || len(h.Aliases()) == 0 || !slices.Contains(h.Models(), h.DefaultModel()) {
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

func TestAgyHarnessContract(t *testing.T) {
	oauthSec := "agy-contract-oauth-" + strings.Repeat("K4", 8)

	harnesstest.RunContract(t, harnesstest.ContractConfig{
		Name:            "agy",
		ExpectedAliases: []string{"antigravity"},
		DefaultModel:    "auto",
		InvalidModel:    "--bad-flag",
		NewAdapter: func(t *testing.T, r sandbox.Runner, store secret.Store) harness.Harness {
			if err := store.Set(context.Background(), "agy-oauth", []byte(oauthSec)); err != nil {
				t.Fatalf("store.Set: %v", err)
			}
			h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, store, "", r)
			if err != nil {
				t.Fatalf("agy.New: %v", err)
			}
			return h
		},
		SeedSuccess: func(s *harnesstest.StubRunner) {
			s.SetExec(sandbox.RunResult{
				Stdout: []byte(`{"response":"**No findings.** — clean\n","stats":{"outputTokens":120}}`),
			}, nil)
		},
		SeedAuthFault: func(s *harnesstest.StubRunner) {
			s.SetExec(sandbox.RunResult{
				Stdout:   []byte(fmt.Sprintf(`{"error":{"type":"AuthError","code":401,"message":"unauthorized %s"}}`, oauthSec)),
				Stderr:   []byte("token=" + oauthSec),
				ExitCode: 1,
			}, errors.New("exit status 1"))
		},
		ExpectedStripEnv: []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "ANTHROPIC_API_KEY", "GITHUB_TOKEN", "LINEAR_API_KEY"},
		ExpectedSeedFiles: []string{
			".gemini/antigravity-cli/settings.json",
			".gemini/antigravity-cli/antigravity-oauth-token",
		},
		ExpectedHarvestFiles:  []string{".gemini/antigravity-cli/antigravity-oauth-token"},
		ExpectedArgSubstrings: []string{"--model", "gemini-4-hydrogen-high", "--output-format", "json"},
		SecretValues:          []string{oauthSec},
	})
}

func TestAgyExecuteRealEnvelopes(t *testing.T) {
	ctx := context.Background()

	successCases := []struct {
		name           string
		stdout         string
		wantResult     string
		wantMinTokens  int
		wantExactToken int
	}{
		{
			name:           "response-with-usage-output-tokens",
			stdout:         `{"response":"**No findings.**","usage":{"output_tokens":42}}`,
			wantResult:     "**No findings.**",
			wantExactToken: 42,
		},
		{
			name:           "result-field-with-usage-output-tokens",
			stdout:         `{"result":"**No findings.**","usage":{"output_tokens":18}}`,
			wantResult:     "**No findings.**",
			wantExactToken: 18,
		},
		{
			name:          "response-without-usage-or-stats",
			stdout:        `{"response":"**No findings.**"}`,
			wantResult:    "**No findings.**",
			wantMinTokens: 1,
		},
	}

	for _, tc := range successCases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &harnesstest.StubRunner{}
			stub.SetExec(sandbox.RunResult{Stdout: []byte(tc.stdout)}, nil)
			h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "", stub)
			if err != nil {
				t.Fatalf("agy.New: %v", err)
			}
			rm, err := h.ResolveModel("")
			if err != nil {
				t.Fatalf("ResolveModel: %v", err)
			}
			out, err := h.Execute(ctx, harness.InvocationRequest{
				Model:      rm,
				Task:       "Review PR #14",
				WorkDir:    "/tmp/work-real-env",
				HomeDir:    "/tmp/home-real-env",
				RuntimeDir: "/tmp/rt-real-env",
			})
			if err != nil {
				t.Fatalf("Execute(%s) error: %v", tc.name, err)
			}
			if out.RawResult != tc.wantResult {
				t.Fatalf("RawResult = %q, want %q", out.RawResult, tc.wantResult)
			}
			if tc.wantExactToken > 0 && out.OutputTokens != tc.wantExactToken {
				t.Fatalf("OutputTokens = %d, want %d", out.OutputTokens, tc.wantExactToken)
			}
			if tc.wantMinTokens > 0 && out.OutputTokens < tc.wantMinTokens {
				t.Fatalf("OutputTokens = %d, want >= %d", out.OutputTokens, tc.wantMinTokens)
			}
		})
	}

	emptyCases := []struct {
		name   string
		stdout string
	}{
		{name: "empty-object", stdout: `{}`},
		{name: "whitespace-response-with-usage", stdout: `{"response":"   \n\t  ","usage":{"output_tokens":10}}`},
		{name: "whitespace-result-with-stats", stdout: `{"result":"  \t ","stats":{"outputTokens":7}}`},
	}

	for _, tc := range emptyCases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &harnesstest.StubRunner{}
			stub.SetExec(sandbox.RunResult{Stdout: []byte(tc.stdout)}, nil)
			h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "", stub)
			if err != nil {
				t.Fatalf("agy.New: %v", err)
			}
			rm, err := h.ResolveModel("")
			if err != nil {
				t.Fatalf("ResolveModel: %v", err)
			}
			_, err = h.Execute(ctx, harness.InvocationRequest{
				Model:      rm,
				Task:       "Review PR #14",
				WorkDir:    "/tmp/work-empty",
				HomeDir:    "/tmp/home-empty",
				RuntimeDir: "/tmp/rt-empty",
			})
			if err == nil || !strings.Contains(err.Error(), "agy: empty output") {
				t.Fatalf("Execute(%s) err = %v, want error containing %q", tc.name, err, "agy: empty output")
			}
		})
	}
}

func TestAgySettingsJSON(t *testing.T) {
	ctx := context.Background()
	stub := &harnesstest.StubRunner{}
	stub.SetExec(sandbox.RunResult{
		Stdout: []byte(`{"response":"**No findings.**","usage":{"output_tokens":12}}`),
	}, nil)

	h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "", stub)
	if err != nil {
		t.Fatalf("agy.New: %v", err)
	}
	rm, err := h.ResolveModel("")
	if err != nil {
		t.Fatalf("ResolveModel: %v", err)
	}
	workDir := "/tmp/work-settings-check"
	homeDir := "/tmp/home-settings-check"
	if _, err := h.Execute(ctx, harness.InvocationRequest{
		Model:      rm,
		Task:       "Review PR #14",
		WorkDir:    workDir,
		HomeDir:    homeDir,
		RuntimeDir: "/tmp/rt-settings-check",
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	captured, _, ok := stub.LastExec()
	if !ok {
		t.Fatal("expected captured execution request")
	}
	seed, exists := captured.SeedFiles[".gemini/antigravity-cli/settings.json"]
	if !exists {
		t.Fatal("SeedFiles missing .gemini/antigravity-cli/settings.json")
	}

	var cfg struct {
		TrustedWorkspaces []string `json:"trustedWorkspaces"`
		ToolPermission    string   `json:"toolPermission"`
		Permissions       struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(seed.Content, &cfg); err != nil {
		t.Fatalf("unmarshal settings.json: %v (raw=%s)", err, string(seed.Content))
	}
	if !slices.Equal(cfg.TrustedWorkspaces, []string{workDir}) {
		t.Fatalf("trustedWorkspaces = %v, want [%q]", cfg.TrustedWorkspaces, workDir)
	}
	if cfg.ToolPermission != "request-review" {
		t.Fatalf("toolPermission = %q, want %q", cfg.ToolPermission, "request-review")
	}
	if !slices.Contains(cfg.Permissions.Allow, "read_file("+workDir+")") {
		t.Fatalf("permissions.allow = %v, missing read_file(%s)", cfg.Permissions.Allow, workDir)
	}
	if len(cfg.Permissions.Deny) == 0 {
		t.Fatal("permissions.deny expected non-empty")
	}
}

func TestAgyRealCLIFlags(t *testing.T) {
	bin, err := exec.LookPath("agy")
	if err != nil {
		t.Logf("agy binary not in PATH (%v); real CLI flag check inactive", err)
		return
	}
	out, err := exec.Command(bin, "--help").CombinedOutput()
	if err != nil {
		t.Fatalf("%s --help failed: %v\n%s", bin, err, string(out))
	}
	helpText := string(out)
	for _, flag := range []string{"-p", "--model", "--effort", "--disable-slash-commands", "--output-format"} {
		if !strings.Contains(helpText, flag) {
			t.Fatalf("agy --help output missing flag %q:\n%s", flag, helpText)
		}
	}
}
