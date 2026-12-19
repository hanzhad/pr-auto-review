package review_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type fakeForge struct {
	pr        model.PullRequest
	submitted []forge.SubmitReviewRequest
	checkRuns []forge.CheckRunRequest
	submitErr error
	checkErr  error
}

func (f *fakeForge) Name() string { return "github-app" }
func (f *fakeForge) WhoAmI(context.Context) (model.Identity, error) {
	return model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true}, nil
}
func (f *fakeForge) GitToken(context.Context) (string, error) { return "fake-git-tok", nil }
func (f *fakeForge) GetPR(context.Context, string, int) (model.PullRequest, error) {
	return f.pr, nil
}
func (f *fakeForge) GetCIStatus(context.Context, string, string) (model.CIStatus, error) {
	return model.CIStatus{State: model.CISettled}, nil
}
func (f *fakeForge) ListReviews(context.Context, string, int) ([]model.Review, error) {
	return nil, nil
}
func (f *fakeForge) ListReviewComments(context.Context, string, int) ([]model.Comment, error) {
	return nil, nil
}
func (f *fakeForge) ListIssueComments(context.Context, string, int) ([]model.Comment, error) {
	return nil, nil
}
func (f *fakeForge) Health(context.Context, string) error { return nil }
func (f *fakeForge) SubmitReview(_ context.Context, _ string, _ int, req forge.SubmitReviewRequest) (forge.SubmitReviewResult, error) {
	f.submitted = append(f.submitted, req)
	if f.submitErr != nil {
		return forge.SubmitReviewResult{}, f.submitErr
	}
	ev := "COMMENT"
	switch req.Verdict.Kind {
	case model.VerdictClean:
		ev = "APPROVE"
	case model.VerdictFindings:
		ev = "REQUEST_CHANGES"
	}
	return forge.SubmitReviewResult{EventPosted: ev, HTTPStatus: 200}, nil
}
func (f *fakeForge) PublishCheckRun(_ context.Context, _ string, req forge.CheckRunRequest) error {
	f.checkRuns = append(f.checkRuns, req)
	return f.checkErr
}
func (f *fakeForge) ListOpenPRs(context.Context, string, forge.ListOptions, string) (forge.PRListResult, error) {
	return forge.PRListResult{}, nil
}
func (f *fakeForge) OnlyBaseMergesSince(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}

type fakeHarness struct {
	execCount int
	lastReq   harness.InvocationRequest
	onExecute func(harness.InvocationRequest)
	out       harness.ReviewOutput
	err       error
}

func (*fakeHarness) Name() string         { return "claude-code" }
func (*fakeHarness) Aliases() []string    { return []string{"claude"} }
func (*fakeHarness) Models() []string     { return []string{"sonnet", "haiku"} }
func (*fakeHarness) DefaultModel() string { return "sonnet" }
func (*fakeHarness) ResolveModel(raw string) (harness.ResolvedModel, error) {
	if raw == "" {
		raw = "sonnet"
	}
	return harness.ResolvedModel{Alias: raw, ID: raw}, nil
}
func (*fakeHarness) Probe(context.Context) error { return nil }
func (h *fakeHarness) Execute(_ context.Context, req harness.InvocationRequest) (harness.ReviewOutput, error) {
	h.execCount++
	h.lastReq = req
	if h.onExecute != nil {
		h.onExecute(req)
	}
	return h.out, h.err
}
func (*fakeHarness) ParseVerdict(text string) model.Verdict { return harness.ParseVerdict(text) }
func (*fakeHarness) ExtractError(stdout, stderr []byte) string {
	return harness.PlainError(nil, stdout, stderr)
}

func initCustomBareFixture(t *testing.T, baseFiles, prFiles map[string]string) (bareDir, headSHA string) {
	t.Helper()
	seed := filepath.Join(t.TempDir(), "seed")
	runGit(t, "", "init", "-b", "v2", seed)
	runGit(t, seed, "config", "user.name", "Test Bot")
	runGit(t, seed, "config", "user.email", "bot@example.com")
	for rel, body := range baseFiles {
		full := filepath.Join(seed, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runGit(t, seed, "add", ".")
	runGit(t, seed, "commit", "-m", "base")

	bareDir = filepath.Join(t.TempDir(), "origin.git")
	runGit(t, "", "clone", "--bare", seed, bareDir)

	prDir := filepath.Join(t.TempDir(), "pr")
	runGit(t, "", "clone", bareDir, prDir)
	runGit(t, prDir, "config", "user.name", "Author")
	runGit(t, prDir, "config", "user.email", "author@example.org")
	runGit(t, prDir, "checkout", "-b", "feat/run-test")
	for rel, body := range prFiles {
		full := filepath.Join(prDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runGit(t, prDir, "add", ".")
	runGit(t, prDir, "commit", "-m", "pr change")
	headSHA = runGit(t, prDir, "rev-parse", "HEAD")
	runGit(t, prDir, "push", "origin", "HEAD:refs/pull/7/head")
	return bareDir, headSHA
}

func assertRunCleanup(t *testing.T, matRoot, cloneRoot string) {
	t.Helper()
	if entries, err := os.ReadDir(matRoot); err == nil && len(entries) != 0 {
		t.Fatalf("material root not cleaned up: %v", entries)
	}
	wtRoot := filepath.Join(cloneRoot, "acme", "api", ".git", "worktrees")
	if entries, err := os.ReadDir(wtRoot); err == nil && len(entries) != 0 {
		t.Fatalf("git worktrees not cleaned up: %v", entries)
	}
}

func baseRunConfig(rtDir string, pubCheck bool) model.Config {
	return model.Config{
		Version: 2,
		Secrets: model.SecretsConfig{Mode: "ram", RuntimeDir: rtDir},
		Defaults: model.DefaultsConfig{
			Forge:           "github",
			Harness:         "claude-code",
			Model:           "sonnet",
			PlanOver:        1500,
			PlanOverFiles:   40,
			ReadBudget:      150000,
			Timeout:         "600s",
			PublishCheckRun: pubCheck,
			CheckRunName:    "auto-review",
		},
	}
}

func TestRunFindingsReadingPlanScopeFooterAndCheckRun(t *testing.T) {
	bareDir, headSHA := initReviewBareFixture(t)
	tmp := t.TempDir()
	cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")

	fg := &fakeForge{pr: model.PullRequest{
		Number: 7, Title: "Test PR", Author: "pr-author", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
	}}
	rawReview := strings.Join([]string{
		"Preamble prose that must be discarded.",
		"READING-PLAN-BEGIN",
		"- criteria: #12 -> src/app.go",
		"READING-PLAN-END",
		"AUTO-REVIEW-BEGIN",
		"**1 finding.** — bug in `src/app.go`.",
		"",
		"1. `src/app.go:3` return value mismatch.",
		"",
		"<details><summary>Read: 1 closely</summary>",
		"",
		"| how | files |",
		"|---|---|",
		"| closely | `src/app.go` |",
		"</details>",
	}, "\n")
	h := &fakeHarness{
		out: harness.ReviewOutput{RawResult: rawReview, OutputTokens: 88, CostUSD: 0.02},
		onExecute: func(req harness.InvocationRequest) {
			if _, err := os.Stat(filepath.Join(req.WorkDir, ".git")); !os.IsNotExist(err) {
				t.Errorf("material dir must exclude .git")
			}
			for _, name := range []string{".auto-review-pr.md", ".auto-review-diff.patch"} {
				if _, err := os.Stat(filepath.Join(req.WorkDir, name)); err != nil {
					t.Errorf("material dir missing %s: %v", name, err)
				}
			}
		},
	}

	res, err := review.Run(context.Background(), review.RunRequest{
		Repo:         "acme/api",
		PR:           7,
		CloneRoot:    cloneRoot,
		RemoteURL:    bareDir,
		MaterialRoot: matRoot,
		Config:       baseRunConfig(rtDir, true),
		Store:        secret.NewMemoryStore(),
		Forge:        fg,
		Harness:      h,
	})
	if err != nil {
		t.Fatalf("review.Run: %v", err)
	}
	if h.lastReq.RuntimeDir != rtDir {
		t.Fatalf("Harness.Execute RuntimeDir = %q, want %q", h.lastReq.RuntimeDir, rtDir)
	}
	if res.Verdict.Kind != model.VerdictFindings || res.Verdict.Findings != 1 ||
		res.HeadSHA != headSHA || res.EventPosted != "REQUEST_CHANGES" ||
		!res.CheckRunPosted || res.CheckConclusion != "failure" {
		t.Fatalf("unexpected RunResult: %+v", res)
	}
	if len(fg.submitted) != 1 || len(fg.checkRuns) != 1 {
		t.Fatalf("submitted=%d checkRuns=%d, want 1/1", len(fg.submitted), len(fg.checkRuns))
	}

	body := fg.submitted[0].Body
	for _, forbidden := range []string{"Preamble prose", "READING-PLAN-BEGIN", "AUTO-REVIEW-BEGIN"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("posted body retained %q:\n%s", forbidden, body)
		}
	}
	for _, want := range []string{
		"<details><summary>Reading plan</summary>",
		"- criteria: #12 -> src/app.go",
		"not accounted for",
		"pkg/a_test.go",
		"\n\n---\n_Automated review._ • Commit: " + headSHA[:7] + "\n",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("posted body missing %q:\n%s", want, body)
		}
	}
	mark, err := prompt.ParseMachineMark(body)
	if err != nil || mark.Version != 1 || mark.Tool != "auto-review" || mark.SHA != headSHA || mark.Verdict != "findings" || mark.Findings != 1 {
		t.Fatalf("unexpected MachineMark: %+v (err=%v)", mark, err)
	}
	cr := fg.checkRuns[0]
	if cr.HeadSHA != headSHA || cr.Status != "completed" || cr.Conclusion != "failure" || cr.Name != "auto-review" {
		t.Fatalf("unexpected CheckRunRequest: %+v", cr)
	}
	assertRunCleanup(t, matRoot, cloneRoot)
}

func TestRunCleanAndCheckRunToggle(t *testing.T) {
	bareDir, headSHA := initReviewBareFixture(t)
	for _, pub := range []bool{true, false} {
		t.Run(fmt.Sprintf("publish_check_run=%v", pub), func(t *testing.T) {
			tmp := t.TempDir()
			cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")
			fg := &fakeForge{pr: model.PullRequest{
				Number: 7, Title: "Clean PR", Author: "dev", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
			}}
			h := &fakeHarness{out: harness.ReviewOutput{
				RawResult: "thinking...\nAUTO-REVIEW-BEGIN\n**No findings.** — looks clean.\n", OutputTokens: 15,
			}}
			res, err := review.Run(context.Background(), review.RunRequest{
				Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
				Config: baseRunConfig(rtDir, pub), Store: secret.NewMemoryStore(), Forge: fg, Harness: h,
			})
			if err != nil {
				t.Fatalf("review.Run: %v", err)
			}
			if res.Verdict.Kind != model.VerdictClean || res.CheckRunPosted != pub || len(fg.submitted) != 1 {
				t.Fatalf("unexpected result: %+v submitted=%d", res, len(fg.submitted))
			}
			mark, err := prompt.ParseMachineMark(fg.submitted[0].Body)
			if err != nil || mark.Verdict != "clean" || mark.Findings != 0 || mark.SHA != headSHA {
				t.Fatalf("unexpected MachineMark: %+v (err=%v)", mark, err)
			}
			if pub {
				if len(fg.checkRuns) != 1 || fg.checkRuns[0].Conclusion != "success" || fg.checkRuns[0].HeadSHA != headSHA {
					t.Fatalf("unexpected CheckRuns: %+v", fg.checkRuns)
				}
			} else if len(fg.checkRuns) != 0 {
				t.Fatalf("expected 0 check runs when publish_check_run=false, got %+v", fg.checkRuns)
			}
			assertRunCleanup(t, matRoot, cloneRoot)
		})
	}
}

func TestRunMalformedVerdictNeverPosts(t *testing.T) {
	bareDir, headSHA := initReviewBareFixture(t)
	cases := []struct {
		name string
		raw  string
	}{
		{"unstructured_prose", "AUTO-REVIEW-BEGIN\nEverything looks great to me!\n"},
		{"zero_findings_plural", "AUTO-REVIEW-BEGIN\n**0 findings.** — none\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")
			fg := &fakeForge{pr: model.PullRequest{
				Number: 7, Title: "Malformed", Author: "dev", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
			}}
			h := &fakeHarness{out: harness.ReviewOutput{RawResult: tc.raw, OutputTokens: 10}}

			res, err := review.Run(context.Background(), review.RunRequest{
				Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
				Config: baseRunConfig(rtDir, true), Store: secret.NewMemoryStore(), Forge: fg, Harness: h,
			})
			if !errors.Is(err, review.ErrMalformedVerdict) {
				t.Fatalf("expected ErrMalformedVerdict, got err=%v", err)
			}
			if res.Verdict.Kind != model.VerdictMalformed {
				t.Fatalf("Verdict.Kind = %q, want malformed", res.Verdict.Kind)
			}
			if len(fg.submitted) != 0 || len(fg.checkRuns) != 0 {
				t.Fatalf("malformed verdict must not submit review or check run (sub=%d chk=%d)", len(fg.submitted), len(fg.checkRuns))
			}
			assertRunCleanup(t, matRoot, cloneRoot)
		})
	}
}

func TestRunSkipIfOnlyAndGeneratedOnly(t *testing.T) {
	cases := []struct {
		name       string
		baseFiles  map[string]string
		prFiles    map[string]string
		skipIfOnly []string
		wantKind   model.VerdictKind
	}{
		{
			name:       "skip_if_only_docs",
			baseFiles:  map[string]string{"docs/guide.md": "# v1\n"},
			prFiles:    map[string]string{"docs/guide.md": "# v2\n"},
			skipIfOnly: []string{"*.md", "docs/**"},
			wantKind:   model.VerdictSkippedLowRisk,
		},
		{
			name:      "generated_only",
			baseFiles: map[string]string{".gitattributes": "gen/*.ts linguist-generated\n", "go.sum": "dep v1\n", "gen/out.ts": "// v1\n"},
			prFiles:   map[string]string{"go.sum": "dep v2\n", "gen/out.ts": "// v2\n"},
			wantKind:  model.VerdictSkippedGenerated,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bareDir, headSHA := initCustomBareFixture(t, tc.baseFiles, tc.prFiles)
			tmp := t.TempDir()
			cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")
			cfg := baseRunConfig(rtDir, true)
			cfg.Defaults.SkipIfOnly = tc.skipIfOnly

			fg := &fakeForge{pr: model.PullRequest{
				Number: 7, Title: tc.name, Author: "dev", HeadSHA: headSHA, HeadRef: "feat/run-test", BaseRef: "v2",
			}}
			h := &fakeHarness{}
			res, err := review.Run(context.Background(), review.RunRequest{
				Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
				Config: cfg, Store: secret.NewMemoryStore(), Forge: fg, Harness: h,
			})
			if err != nil {
				t.Fatalf("review.Run: %v", err)
			}
			if h.execCount != 0 {
				t.Fatalf("expected Harness.Execute not to be called, got %d calls", h.execCount)
			}
			if res.Verdict.Kind != tc.wantKind {
				t.Fatalf("Verdict.Kind = %q, want %q", res.Verdict.Kind, tc.wantKind)
			}
			if len(fg.submitted) != 1 || fg.submitted[0].Verdict.Kind != tc.wantKind {
				t.Fatalf("expected SubmitReview with %q, got %+v", tc.wantKind, fg.submitted)
			}
			mark, err := prompt.ParseMachineMark(fg.submitted[0].Body)
			if err != nil || mark.Verdict != "clean" || mark.Findings != 0 || mark.SHA != headSHA {
				t.Fatalf("unexpected skipped MachineMark: %+v (err=%v)", mark, err)
			}
			if len(fg.checkRuns) != 1 || fg.checkRuns[0].Conclusion != "neutral" || fg.checkRuns[0].HeadSHA != headSHA {
				t.Fatalf("expected neutral check run, got %+v", fg.checkRuns)
			}
			assertRunCleanup(t, matRoot, cloneRoot)
		})
	}
}

func TestRunLatchesAuthFaultAndScrubs(t *testing.T) {
	bareDir, headSHA := initReviewBareFixture(t)
	tmp := t.TempDir()
	cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")

	store := secret.NewMemoryStore()
	oauthTok := "run-auth-fault-secret-" + strings.Repeat("Z9", 8)
	if err := store.Set(context.Background(), "claude-oauth", []byte(oauthTok)); err != nil {
		t.Fatalf("store.Set: %v", err)
	}

	cfg := baseRunConfig(rtDir, true)
	cfg.Defaults.HarnessAuth = "claude"
	cfg.Auth = map[string]model.AuthProfile{
		"claude": {Kind: "claude-code", TokenSecret: "claude-oauth"},
	}

	fg := &fakeForge{pr: model.PullRequest{
		Number: 7, Title: "Auth fault", Author: "dev", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
	}}
	h := &fakeHarness{
		err: fmt.Errorf("%w: status 401 unauthorized token=%s", model.ErrAuthFault, oauthTok),
	}

	_, err := review.Run(context.Background(), review.RunRequest{
		Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
		Config: cfg, Store: store, Forge: fg, Harness: h,
	})
	if !errors.Is(err, model.ErrAuthFault) {
		t.Fatalf("expected ErrAuthFault, got %v", err)
	}
	if strings.Contains(err.Error(), oauthTok) {
		t.Fatalf("Run error leaked secret: %q", err.Error())
	}
	if len(fg.submitted) != 0 || len(fg.checkRuns) != 0 {
		t.Fatalf("auth fault must not submit review or check run")
	}

	credKey := harness.CredKey("claude-oauth", store)
	fault, active, fErr := harness.ActiveFault(rtDir, "claude-code", "sonnet", credKey)
	if fErr != nil || !active {
		t.Fatalf("expected latched fault in %s/faults/claude-code.json, got active=%v err=%v", rtDir, active, fErr)
	}
	if strings.Contains(fault.Reason, oauthTok) || fault.Harness != "claude-code" || fault.Model != "sonnet" {
		t.Fatalf("unexpected or leaked fault record: %+v", fault)
	}
	_ = time.Now()
	assertRunCleanup(t, matRoot, cloneRoot)
}
