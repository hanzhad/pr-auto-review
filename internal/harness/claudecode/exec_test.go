package claudecode_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/claudecode"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type fakeRunner struct {
	called bool
	req    sandbox.RunRequest
	res    sandbox.RunResult
	err    error
}

func (f *fakeRunner) Run(_ context.Context, req sandbox.RunRequest) (sandbox.RunResult, error) {
	f.called = true
	f.req = req
	return f.res, f.err
}

func readClaudeFixture(t *testing.T, name string) []byte {
	t.Helper()
	p := filepath.Join("..", "..", "..", "tests", "fixtures", "auto-review", "harness", "claude-code", name)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read fixture %s: %v", p, err)
	}
	return data
}

func TestExecuteInvocationAndSuccess(t *testing.T) {
	ctx := context.Background()
	successJSON := readClaudeFixture(t, "success.json")
	oauthSecret := "claude-exec-oauth-secret-" + strings.Repeat("A1", 8)

	t.Run("with_oauth_secret_and_custom_binary", func(t *testing.T) {
		store := secret.NewMemoryStore()
		if err := store.Set(ctx, "claude-oauth", []byte(oauthSecret)); err != nil {
			t.Fatalf("store.Set: %v", err)
		}
		runner := &fakeRunner{res: sandbox.RunResult{Stdout: successJSON, ExitCode: 0}}
		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code", TokenSecret: "claude-oauth"}, store, "/usr/local/bin/claude-custom", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		rm, err := h.ResolveModel("sonnet")
		if err != nil {
			t.Fatalf("ResolveModel: %v", err)
		}

		req := harness.InvocationRequest{
			Model:    rm,
			Task:     "Review PR #42",
			Guidance: "System guidance text",
			WorkDir:  "/var/cache/auto-review-material/m1",
			HomeDir:  "/tmp/rv-home-1",
		}
		out, err := h.Execute(ctx, req)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !runner.called {
			t.Fatal("expected sandbox.Runner.Run to be called")
		}
		if runner.req.Binary != "/usr/local/bin/claude-custom" {
			t.Fatalf("Binary = %q, want /usr/local/bin/claude-custom", runner.req.Binary)
		}
		wantArgs := []string{
			"-p", req.Task,
			"--model", "sonnet",
			"--append-system-prompt", req.Guidance,
			"--tools", "Read,Grep,Glob",
			"--strict-mcp-config",
			"--mcp-config", `{"mcpServers":{}}`,
			"--output-format", "json",
		}
		if !slices.Equal(runner.req.Args, wantArgs) {
			t.Fatalf("Args = %#v, want %#v", runner.req.Args, wantArgs)
		}
		if runner.req.WorkDir != req.WorkDir || runner.req.MaterialDir != req.WorkDir || runner.req.HomeDir != req.HomeDir {
			t.Fatalf("dirs = (work=%q mat=%q home=%q), want (%q, %q, %q)",
				runner.req.WorkDir, runner.req.MaterialDir, runner.req.HomeDir, req.WorkDir, req.WorkDir, req.HomeDir)
		}
		for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
			if !slices.Contains(runner.req.StripEnv, k) {
				t.Fatalf("StripEnv %v missing %q", runner.req.StripEnv, k)
			}
		}
		if !slices.Contains(runner.req.ExtraEnv, "CLAUDE_CODE_OAUTH_TOKEN="+oauthSecret) {
			t.Fatalf("ExtraEnv %v missing CLAUDE_CODE_OAUTH_TOKEN", runner.req.ExtraEnv)
		}
		if !strings.HasPrefix(out.RawResult, "**1 finding.**") {
			t.Fatalf("RawResult = %q, want prefix **1 finding.**", out.RawResult)
		}
		if out.OutputTokens != 412 {
			t.Fatalf("OutputTokens = %d, want 412", out.OutputTokens)
		}
		if math.Abs(out.CostUSD-0.0731) > 1e-6 {
			t.Fatalf("CostUSD = %v, want 0.0731", out.CostUSD)
		}
	})

	t.Run("without_oauth_secret_strips_oauth_env", func(t *testing.T) {
		runner := &fakeRunner{res: sandbox.RunResult{Stdout: successJSON, ExitCode: 0}}
		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, secret.NewMemoryStore(), "", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		out, err := h.Execute(ctx, harness.InvocationRequest{
			Model:   harness.ResolvedModel{Alias: "opus", ID: "opus"},
			Task:    "task",
			WorkDir: "/tmp/w",
			HomeDir: "/tmp/h",
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if out.OutputTokens != 412 {
			t.Fatalf("OutputTokens = %d, want 412", out.OutputTokens)
		}
		if runner.req.Binary != "claude" {
			t.Fatalf("default Binary = %q, want claude", runner.req.Binary)
		}
		for _, kv := range runner.req.ExtraEnv {
			if strings.HasPrefix(kv, "CLAUDE_CODE_OAUTH_TOKEN=") {
				t.Fatalf("ExtraEnv should not inject CLAUDE_CODE_OAUTH_TOKEN without TokenSecret: %v", runner.req.ExtraEnv)
			}
		}
		if !slices.Contains(runner.req.StripEnv, "CLAUDE_CODE_OAUTH_TOKEN") {
			t.Fatalf("StripEnv %v should strip CLAUDE_CODE_OAUTH_TOKEN when TokenSecret is empty", runner.req.StripEnv)
		}
	})
}

func TestExecuteOutputTokenChecks(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		stdout     []byte
		wantTokens int
		wantErr    bool
	}{
		{
			name: "model_usage_sum_fallback_when_usage_zero",
			stdout: []byte(`{
				"type":"result","subtype":"success","is_error":false,
				"result":"**No findings.** — clean\n",
				"total_cost_usd":0.02,
				"usage":{"input_tokens":10,"output_tokens":0},
				"modelUsage":{"claude-a":{"outputTokens":3},"claude-b":{"outputTokens":7}}
			}`),
			wantTokens: 10,
		},
		{
			name: "usage_output_tokens_when_model_usage_absent",
			stdout: []byte(`{
				"type":"result","subtype":"success","is_error":false,
				"result":"**No findings.**\n",
				"usage":{"output_tokens":25}
			}`),
			wantTokens: 25,
		},
		{
			name:    "error_unauthenticated_zero_tokens_rejected",
			stdout:  readClaudeFixture(t, "error-unauthenticated.json"),
			wantErr: true,
		},
		{
			name:    "empty_json_rejected",
			stdout:  readClaudeFixture(t, "empty.json"),
			wantErr: true,
		},
		{
			name: "whitespace_only_result_rejected",
			stdout: []byte(`{
				"type":"result","subtype":"success","is_error":false,
				"result":"   \n\t  ",
				"usage":{"output_tokens":5}
			}`),
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{res: sandbox.RunResult{Stdout: tc.stdout, ExitCode: 0}}
			h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, secret.NewMemoryStore(), "", runner)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			out, err := h.Execute(ctx, harness.InvocationRequest{
				Model:   harness.ResolvedModel{Alias: "sonnet", ID: "sonnet"},
				Task:    "task",
				WorkDir: "/tmp/w",
				HomeDir: "/tmp/h",
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Execute expected error, got %+v", out)
				}
				return
			}
			if err != nil {
				t.Fatalf("Execute failed: %v", err)
			}
			if out.OutputTokens != tc.wantTokens {
				t.Fatalf("OutputTokens = %d, want %d", out.OutputTokens, tc.wantTokens)
			}
		})
	}
}

func TestExecuteEnvelopeAndAuthFaultErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("missing_configured_secret_fails_before_runner", func(t *testing.T) {
		runner := &fakeRunner{}
		h, err := claudecode.New(model.AuthProfile{Kind: "claude-code", TokenSecret: "missing"}, secret.NewMemoryStore(), "", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = h.Execute(ctx, harness.InvocationRequest{Model: harness.ResolvedModel{Alias: "sonnet", ID: "sonnet"}, Task: "t"})
		if !errors.Is(err, model.ErrSecretNotFound) {
			t.Fatalf("expected ErrSecretNotFound, got %v", err)
		}
		if runner.called {
			t.Fatal("runner should not be called when configured secret is missing")
		}
	})

	cases := []struct {
		name             string
		res              sandbox.RunResult
		runErr           error
		wantAuth         bool
		wantModelInvalid bool
		wantQuota        bool
		wantRetryAfter   time.Duration
	}{
		{
			name:     "api_error_401_exit0",
			res:      sandbox.RunResult{Stdout: readClaudeFixture(t, "error-401.json"), ExitCode: 0},
			wantAuth: true,
		},
		{
			name:     "api_error_401_exit1",
			res:      sandbox.RunResult{Stdout: readClaudeFixture(t, "error-401.json"), ExitCode: 1},
			runErr:   errors.New("exit status 1"),
			wantAuth: true,
		},
		{
			name:             "api_error_404",
			res:              sandbox.RunResult{Stdout: readClaudeFixture(t, "error-404.json"), ExitCode: 1},
			runErr:           errors.New("exit status 1"),
			wantModelInvalid: true,
		},
		{
			name:      "api_error_429_not_auth_fault",
			res:       sandbox.RunResult{Stdout: readClaudeFixture(t, "error.json"), ExitCode: 1},
			runErr:    errors.New("exit status 1"),
			wantQuota: true,
		},
		{
			name:           "api_error_429_resets_in",
			res:            sandbox.RunResult{Stdout: []byte(`{"type":"result","subtype":"success","is_error":true,"api_error_status":429,"result":"You have hit your limit. Resets in 45m"}`), ExitCode: 1},
			runErr:         errors.New("exit status 1"),
			wantQuota:      true,
			wantRetryAfter: 45 * time.Minute,
		},
		{
			name: "wrong_type",
			res:  sandbox.RunResult{Stdout: []byte(`{"type":"system","subtype":"success","is_error":false,"result":"ok","usage":{"output_tokens":5}}`)},
		},
		{
			name: "wrong_subtype",
			res:  sandbox.RunResult{Stdout: []byte(`{"type":"result","subtype":"error_max_turns","is_error":false,"result":"ok","usage":{"output_tokens":5}}`)},
		},
		{
			name:   "invalid_json",
			res:    sandbox.RunResult{Stdout: []byte("not json"), Stderr: []byte("boom"), ExitCode: 1},
			runErr: errors.New("exit status 1"),
		},
	}

	oauthSecret := "claude-scrub-oauth-" + strings.Repeat("Z8", 8)
	skTok := "sk-" + "ant-" + "api03-" + strings.Repeat("Ab12_-", 4)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := secret.NewMemoryStore()
			_ = store.Set(ctx, "claude-oauth", []byte(oauthSecret))
			res := tc.res
			res.Stderr = []byte(fmt.Sprintf("%s secret=%s api=%s", string(res.Stderr), oauthSecret, skTok))
			runner := &fakeRunner{res: res, err: tc.runErr}
			h, err := claudecode.New(model.AuthProfile{Kind: "claude-code", TokenSecret: "claude-oauth"}, store, "", runner)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = h.Execute(ctx, harness.InvocationRequest{Model: harness.ResolvedModel{Alias: "sonnet", ID: "sonnet"}, Task: "t"})
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if got := errors.Is(err, model.ErrAuthFault); got != tc.wantAuth {
				t.Fatalf("errors.Is(err, ErrAuthFault) = %v, want %v (err=%v)", got, tc.wantAuth, err)
			}
			if got := errors.Is(err, model.ErrModelInvalid); got != tc.wantModelInvalid {
				t.Fatalf("errors.Is(err, ErrModelInvalid) = %v, want %v (err=%v)", got, tc.wantModelInvalid, err)
			}
			if got := errors.Is(err, model.ErrQuotaExhausted); got != tc.wantQuota {
				t.Fatalf("errors.Is(err, ErrQuotaExhausted) = %v, want %v (err=%v)", got, tc.wantQuota, err)
			}
			if tc.wantRetryAfter > 0 {
				var qe model.QuotaExhaustedError
				if !errors.As(err, &qe) {
					t.Fatalf("expected errors.As(err, QuotaExhaustedError), got %v", err)
				}
				if qe.RetryAfter != tc.wantRetryAfter {
					t.Fatalf("RetryAfter = %v, want %v", qe.RetryAfter, tc.wantRetryAfter)
				}
			}
			if strings.Contains(err.Error(), oauthSecret) || strings.Contains(err.Error(), skTok) {
				t.Fatalf("error leaked secret: %q", err.Error())
			}
		})
	}
}

func TestExtractError(t *testing.T) {
	h, err := claudecode.New(model.AuthProfile{Kind: "claude-code"}, secret.NewMemoryStore(), "", nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if msg := h.ExtractError(readClaudeFixture(t, "error-401.json"), nil); !strings.Contains(msg, "401") {
		t.Fatalf("ExtractError(401) = %q, want 401", msg)
	}
	if msg := h.ExtractError(readClaudeFixture(t, "error.json"), nil); !strings.Contains(msg, "429") && !strings.Contains(msg, "limit") {
		t.Fatalf("ExtractError(429) = %q, want 429/limit", msg)
	}
	if msg := h.ExtractError([]byte("plain out"), []byte("stderr detail\n")); !strings.Contains(msg, "stderr detail") {
		t.Fatalf("ExtractError(stderr) = %q, want stderr detail", msg)
	}
}
