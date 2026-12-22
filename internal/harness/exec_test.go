package harness_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/factory"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type stubRunner struct {
	called bool
	req    sandbox.RunRequest
	res    sandbox.RunResult
	err    error
}

func (s *stubRunner) Run(_ context.Context, req sandbox.RunRequest) (sandbox.RunResult, error) {
	s.called = true
	s.req = req
	return s.res, s.err
}

func TestTypesAndFactoryWithRunner(t *testing.T) {
	_ = harness.InvocationRequest{
		Model:    harness.ResolvedModel{Alias: "sonnet", ID: "sonnet", Effort: "high"},
		Task:     "review task",
		Guidance: "review guidance",
		WorkDir:  "/tmp/work",
		HomeDir:  "/tmp/home",
	}
	_ = harness.InvocationSpec{
		Binary:   "claude",
		Args:     []string{"-p", "task"},
		ExtraEnv: []string{"A=1"},
		StripEnv: []string{"B"},
		SeedFiles: map[string]harness.SeedFile{
			"cfg": {RelPath: "cfg", Content: []byte("{}"), Mode: 0o600},
		},
		HarvestFiles:    []string{"tok"},
		HarvestMaxBytes: 65536,
	}
	_ = harness.ReviewOutput{
		RawResult:    "**No findings.**",
		OutputTokens: 12,
		CostUSD:      0.01,
		Harvested:    map[string][]byte{"tok": []byte("v")},
	}

	store := secret.NewMemoryStore()
	runner := &stubRunner{}

	cases := []struct {
		kind     string
		wantName string
		runner   sandbox.Runner
		wantErr  bool
	}{
		{kind: "claude-code", wantName: "claude-code", runner: nil},
		{kind: "claude", wantName: "claude-code", runner: runner},
		{kind: "agy", wantName: "agy", runner: nil},
		{kind: "antigravity", wantName: "agy", runner: runner},
		{kind: "unknown-harness", wantErr: true, runner: runner},
	}

	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			h, err := factory.New(model.AuthProfile{Kind: tc.kind}, store, "", tc.runner)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("factory.New(%q) expected error", tc.kind)
				}
				return
			}
			if err != nil {
				t.Fatalf("factory.New(%q): %v", tc.kind, err)
			}
			if h.Name() != tc.wantName {
				t.Fatalf("Name() = %q, want %q", h.Name(), tc.wantName)
			}
		})
	}
}

func TestParseVerdictAcrossHarnesses(t *testing.T) {
	store := secret.NewMemoryStore()
	runner := &stubRunner{}
	harnesses := make([]harness.Harness, 0, 2)
	for _, kind := range []string{"claude-code", "agy"} {
		h, err := factory.New(model.AuthProfile{Kind: kind}, store, "", runner)
		if err != nil {
			t.Fatalf("factory.New(%q): %v", kind, err)
		}
		harnesses = append(harnesses, h)
	}

	cases := []struct {
		name         string
		reviewText   string
		wantKind     model.VerdictKind
		wantFindings int
	}{
		{
			name:         "clean_with_summary",
			reviewText:   "**No findings.** — everything looks clean.\n",
			wantKind:     model.VerdictClean,
			wantFindings: 0,
		},
		{
			name:         "clean_with_leading_blank_lines",
			reviewText:   "\n\n  **No findings.**\n",
			wantKind:     model.VerdictClean,
			wantFindings: 0,
		},
		{
			name:         "single_finding",
			reviewText:   "**1 finding.** — nil pointer on retry\n\n1. `a.go:10` ...",
			wantKind:     model.VerdictFindings,
			wantFindings: 1,
		},
		{
			name:         "multiple_findings",
			reviewText:   "**4 findings.** — four issues found\n",
			wantKind:     model.VerdictFindings,
			wantFindings: 4,
		},
		{
			name:         "double_digit_findings",
			reviewText:   "**12 findings.** — twelve issues\n",
			wantKind:     model.VerdictFindings,
			wantFindings: 12,
		},
		{
			name:         "skipped_low_risk",
			reviewText:   "**Skipped — low-risk paths only.**\n",
			wantKind:     model.VerdictSkippedLowRisk,
			wantFindings: 0,
		},
		{
			name:         "skipped_generated",
			reviewText:   "**Skipped — generated files only.**\n",
			wantKind:     model.VerdictSkippedGenerated,
			wantFindings: 0,
		},
		{
			name:         "zero_findings_plural_is_malformed",
			reviewText:   "**0 findings.** — nothing wrong\n",
			wantKind:     model.VerdictMalformed,
			wantFindings: 0,
		},
		{
			name:         "zero_finding_singular_is_malformed",
			reviewText:   "**0 finding.**\n",
			wantKind:     model.VerdictMalformed,
			wantFindings: 0,
		},
		{
			name:         "empty_is_malformed",
			reviewText:   "",
			wantKind:     model.VerdictMalformed,
			wantFindings: 0,
		},
		{
			name:         "whitespace_is_malformed",
			reviewText:   "   \n\t\n",
			wantKind:     model.VerdictMalformed,
			wantFindings: 0,
		},
		{
			name:         "unstructured_prose_is_malformed",
			reviewText:   "Looks good to me, no issues detected.\n",
			wantKind:     model.VerdictMalformed,
			wantFindings: 0,
		},
	}

	for _, h := range harnesses {
		for _, tc := range cases {
			t.Run(h.Name()+"/"+tc.name, func(t *testing.T) {
				got := h.ParseVerdict(tc.reviewText)
				if got.Kind != tc.wantKind || got.Findings != tc.wantFindings {
					t.Fatalf("ParseVerdict(%q) = %+v, want Kind=%q Findings=%d",
						tc.reviewText, got, tc.wantKind, tc.wantFindings)
				}
				if tc.wantKind != model.VerdictMalformed && strings.TrimSpace(got.Summary) == "" {
					t.Fatalf("ParseVerdict(%q) returned empty Summary", tc.reviewText)
				}
			})
		}
	}
}

func TestExtractErrorContractAcrossHarnesses(t *testing.T) {
	store := secret.NewMemoryStore()
	runner := &stubRunner{}
	for _, kind := range []string{"claude-code", "agy"} {
		h, err := factory.New(model.AuthProfile{Kind: kind}, store, "", runner)
		if err != nil {
			t.Fatalf("factory.New(%q): %v", kind, err)
		}
		if got := h.ExtractError(nil, []byte("plain stderr failure\n")); !strings.Contains(got, "plain stderr failure") {
			t.Fatalf("%s.ExtractError(nil, stderr) = %q, want substring", kind, got)
		}
		_ = h.ExtractError(nil, nil)
	}
}

func TestExecutePreservesRunErrorChainAndScrubs(t *testing.T) {
	ctx := context.Background()
	tok := "harness-wrap-secret-" + strings.Repeat("Q9", 8)
	skTok := "sk-" + "ant-" + "api03-" + strings.Repeat("Xy78_-", 4)
	sentinels := []struct {
		name     string
		sentinel error
	}{
		{name: "deadline_exceeded", sentinel: context.DeadlineExceeded},
		{name: "canceled", sentinel: context.Canceled},
		{name: "perimeter_failed", sentinel: model.ErrPerimeterFailed},
	}

	for _, kind := range []string{"claude-code", "agy"} {
		for _, tc := range sentinels {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				store := secret.NewMemoryStore()
				if err := store.Set(ctx, "tok", []byte(tok)); err != nil {
					t.Fatalf("store.Set: %v", err)
				}
				runner := &stubRunner{
					res: sandbox.RunResult{Stderr: []byte("stderr leak " + tok + " " + skTok), ExitCode: 1},
					err: fmt.Errorf("runner fault %s: %w", tok, tc.sentinel),
				}
				h, err := factory.New(model.AuthProfile{Kind: kind, TokenSecret: "tok"}, store, "", runner)
				if err != nil {
					t.Fatalf("factory.New(%q): %v", kind, err)
				}
				rm, err := h.ResolveModel("")
				if err != nil {
					t.Fatalf("ResolveModel: %v", err)
				}
				_, err = h.Execute(ctx, harness.InvocationRequest{
					Model:   rm,
					Task:    "task",
					WorkDir: "/tmp/w",
					HomeDir: "/tmp/h",
				})
				if !errors.Is(err, tc.sentinel) {
					t.Fatalf("errors.Is(err, %v) = false (err=%v)", tc.sentinel, err)
				}
				if strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), skTok) {
					t.Fatalf("error leaked secret: %q", err.Error())
				}
			})
		}
	}
}

func TestExecuteJSONForwardsRuntimeDir(t *testing.T) {
	runner := &stubRunner{res: sandbox.RunResult{Stdout: []byte(`{"ok":true}`)}}
	var out struct {
		OK bool `json:"ok"`
	}
	const rtDir = "/tmp/auto-review-rt-test"
	_, _, err := harness.ExecuteJSON(
		context.Background(),
		"test-harness",
		secret.NewMemoryStore(),
		"",
		runner,
		harness.InvocationRequest{
			WorkDir:    "/tmp/w",
			HomeDir:    "/tmp/h",
			RuntimeDir: rtDir,
		},
		func([]byte) (harness.InvocationSpec, error) {
			return harness.InvocationSpec{Binary: "fake"}, nil
		},
		&out,
		func(bool, []byte, []byte, error) error { return nil },
		func(_, stderr []byte) string { return string(stderr) },
	)
	if err != nil {
		t.Fatalf("ExecuteJSON failed: %v", err)
	}
	if !runner.called || runner.req.RuntimeDir != rtDir {
		t.Fatalf("sandbox.RunRequest.RuntimeDir = %q, want %q", runner.req.RuntimeDir, rtDir)
	}
}
