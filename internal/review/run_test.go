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

	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/harnesstest"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func newReviewFakeForge(pr model.PullRequest) *forgetest.FakeForge {
	fg := forgetest.NewFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
	fg.DefaultCI = model.CISettled
	fg.PR = pr
	return fg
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

	fg := newReviewFakeForge(model.PullRequest{
		Number: 7, Title: "Test PR", Author: "pr-author", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
	})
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
	h := &harnesstest.FakeHarness{
		Out: harness.ReviewOutput{RawResult: rawReview, OutputTokens: 88, CostUSD: 0.02},
		OnExecute: func(req harness.InvocationRequest) {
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
	if h.LastReq.RuntimeDir != rtDir {
		t.Fatalf("Harness.Execute RuntimeDir = %q, want %q", h.LastReq.RuntimeDir, rtDir)
	}
	if res.Verdict.Kind != model.VerdictFindings || res.Verdict.Findings != 1 ||
		res.HeadSHA != headSHA || res.EventPosted != "REQUEST_CHANGES" ||
		!res.CheckRunPosted || res.CheckConclusion != "failure" {
		t.Fatalf("unexpected RunResult: %+v", res)
	}
	if len(fg.Submitted) != 1 || len(fg.CheckRuns) != 1 {
		t.Fatalf("submitted=%d checkRuns=%d, want 1/1", len(fg.Submitted), len(fg.CheckRuns))
	}

	body := fg.Submitted[0].Body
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
	if !prompt.IsAutomatedReview(body) || strings.Contains(body, "<!--") {
		t.Fatalf("unexpected formatted body:\n%s", body)
	}
	cr := fg.CheckRuns[0]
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
			fg := newReviewFakeForge(model.PullRequest{
				Number: 7, Title: "Clean PR", Author: "dev", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
			})
			h := &harnesstest.FakeHarness{Out: harness.ReviewOutput{
				RawResult: "thinking...\nAUTO-REVIEW-BEGIN\n**No findings.** — looks clean.\n", OutputTokens: 15,
			}}
			res, err := review.Run(context.Background(), review.RunRequest{
				Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
				Config: baseRunConfig(rtDir, pub), Store: secret.NewMemoryStore(), Forge: fg, Harness: h,
			})
			if err != nil {
				t.Fatalf("review.Run: %v", err)
			}
			if res.Verdict.Kind != model.VerdictClean || res.CheckRunPosted != pub || len(fg.Submitted) != 1 {
				t.Fatalf("unexpected result: %+v submitted=%d", res, len(fg.Submitted))
			}
			if !prompt.IsAutomatedReview(fg.Submitted[0].Body) || strings.Contains(fg.Submitted[0].Body, "<!--") {
				t.Fatalf("unexpected formatted body:\n%s", fg.Submitted[0].Body)
			}
			if pub {
				if len(fg.CheckRuns) != 1 || fg.CheckRuns[0].Conclusion != "success" || fg.CheckRuns[0].HeadSHA != headSHA {
					t.Fatalf("unexpected CheckRuns: %+v", fg.CheckRuns)
				}
			} else if len(fg.CheckRuns) != 0 {
				t.Fatalf("expected 0 check runs when publish_check_run=false, got %+v", fg.CheckRuns)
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
			fg := newReviewFakeForge(model.PullRequest{
				Number: 7, Title: "Malformed", Author: "dev", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
			})
			h := &harnesstest.FakeHarness{Out: harness.ReviewOutput{RawResult: tc.raw, OutputTokens: 10}}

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
			if len(fg.Submitted) != 0 || len(fg.CheckRuns) != 0 {
				t.Fatalf("malformed verdict must not submit review or check run (sub=%d chk=%d)", len(fg.Submitted), len(fg.CheckRuns))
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

			fg := newReviewFakeForge(model.PullRequest{
				Number: 7, Title: tc.name, Author: "dev", HeadSHA: headSHA, HeadRef: "feat/run-test", BaseRef: "v2",
			})
			h := &harnesstest.FakeHarness{}
			res, err := review.Run(context.Background(), review.RunRequest{
				Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
				Config: cfg, Store: secret.NewMemoryStore(), Forge: fg, Harness: h,
			})
			if err != nil {
				t.Fatalf("review.Run: %v", err)
			}
			if h.ExecCount != 0 {
				t.Fatalf("expected Harness.Execute not to be called, got %d calls", h.ExecCount)
			}
			if res.Verdict.Kind != tc.wantKind {
				t.Fatalf("Verdict.Kind = %q, want %q", res.Verdict.Kind, tc.wantKind)
			}
			if len(fg.Submitted) != 1 || fg.Submitted[0].Verdict.Kind != tc.wantKind {
				t.Fatalf("expected SubmitReview with %q, got %+v", tc.wantKind, fg.Submitted)
			}
			if !prompt.IsAutomatedReview(fg.Submitted[0].Body) || strings.Contains(fg.Submitted[0].Body, "<!--") {
				t.Fatalf("unexpected skipped body:\n%s", fg.Submitted[0].Body)
			}
			if len(fg.CheckRuns) != 1 || fg.CheckRuns[0].Conclusion != "neutral" || fg.CheckRuns[0].HeadSHA != headSHA {
				t.Fatalf("expected neutral check run, got %+v", fg.CheckRuns)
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

	fg := newReviewFakeForge(model.PullRequest{
		Number: 7, Title: "Auth fault", Author: "dev", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
	})
	h := &harnesstest.FakeHarness{
		Store: store,
		Err:   fmt.Errorf("%w: status 401 unauthorized token=%s", model.ErrAuthFault, oauthTok),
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
	if len(fg.Submitted) != 0 || len(fg.CheckRuns) != 0 {
		t.Fatalf("auth fault must not submit review or check run")
	}

	credKey := harness.CredKey("claude-oauth", store)
	fault, active, fErr := harness.ActiveAuthFault(rtDir, "claude", "claude-code", credKey)
	if fErr != nil || !active {
		t.Fatalf("expected latched scoped auth fault for claude, got active=%v err=%v", active, fErr)
	}
	if strings.Contains(fault.Reason, oauthTok) || fault.Harness != "claude-code" || fault.HarnessAuth != "claude" {
		t.Fatalf("unexpected or leaked fault record: %+v", fault)
	}
	if _, legacyActive, lErr := harness.ActiveFault(rtDir, "claude-code", "sonnet", credKey); lErr != nil || legacyActive {
		t.Fatalf("expected no legacy unscoped fault when harness_auth is set, got active=%v err=%v", legacyActive, lErr)
	}
	_ = time.Now()
	assertRunCleanup(t, matRoot, cloneRoot)
}

func TestRunNonBlockingFindingsAppAndHuman(t *testing.T) {
	t.Run("github_app_neutral_check_run", func(t *testing.T) {
		bareDir, headSHA := initReviewBareFixture(t)
		tmp := t.TempDir()
		cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")

		fg := newReviewFakeForge(model.PullRequest{
			Number: 7, Title: "Test PR", Author: "pr-author", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
		})
		rawReview := strings.Join([]string{
			"AUTO-REVIEW-BEGIN",
			"**2 non-blocking findings.** — PR description items only.",
			"",
			"1. PR description omits rollout note.",
			"2. PR description omits test command.",
		}, "\n")
		h := &harnesstest.FakeHarness{
			Out: harness.ReviewOutput{RawResult: rawReview, OutputTokens: 42, CostUSD: 0.01},
		}

		res, err := review.Run(context.Background(), review.RunRequest{
			Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
			Config: baseRunConfig(rtDir, true), Store: secret.NewMemoryStore(), Forge: fg, Harness: h,
		})
		if err != nil {
			t.Fatalf("review.Run(app): %v", err)
		}
		if res.Verdict.Kind != model.VerdictFindings || res.Verdict.Findings != 2 || !res.Verdict.NonBlocking {
			t.Fatalf("Verdict = %+v, want findings=2 non_blocking=true", res.Verdict)
		}
		if res.EventPosted != "COMMENT" {
			t.Fatalf("EventPosted = %q, want COMMENT", res.EventPosted)
		}
		if len(fg.Submitted) != 1 || !fg.Submitted[0].Verdict.NonBlocking {
			t.Fatalf("expected 1 submitted non-blocking review, got %+v", fg.Submitted)
		}
		if !prompt.IsAutomatedReview(fg.Submitted[0].Body) || strings.Contains(fg.Submitted[0].Body, "<!--") {
			t.Fatalf("unexpected non-blocking body:\n%s", fg.Submitted[0].Body)
		}
		if !res.CheckRunPosted || res.CheckConclusion != "neutral" {
			t.Fatalf("CheckRunPosted=%v CheckConclusion=%q, want true/neutral", res.CheckRunPosted, res.CheckConclusion)
		}
		if len(fg.CheckRuns) != 1 || fg.CheckRuns[0].Conclusion != "neutral" || fg.CheckRuns[0].Title != "2 non-blocking finding(s)" || fg.CheckRuns[0].HeadSHA != headSHA {
			t.Fatalf("unexpected CheckRuns: %+v", fg.CheckRuns)
		}
		assertRunCleanup(t, matRoot, cloneRoot)
	})

	t.Run("human_account_comment_without_check_run", func(t *testing.T) {
		bareDir, headSHA := initReviewBareFixture(t)
		tmp := t.TempDir()
		cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")

		fg := forgetest.NewFakeForge(model.Identity{Login: "alice", IsApp: false})
		fg.DefaultCI = model.CISettled
		fg.PR = model.PullRequest{
			Number: 7, Title: "Test PR", Author: "bob", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
		}
		rawReview := strings.Join([]string{
			"AUTO-REVIEW-BEGIN",
			"**1 non-blocking finding.** — PR description missing verification summary.",
			"",
			"1. Add verification notes to PR body.",
		}, "\n")
		h := &harnesstest.FakeHarness{
			Out: harness.ReviewOutput{RawResult: rawReview, OutputTokens: 21, CostUSD: 0.01},
		}

		res, err := review.Run(context.Background(), review.RunRequest{
			Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
			Config: baseRunConfig(rtDir, false), Store: secret.NewMemoryStore(), Forge: fg, Harness: h,
		})
		if err != nil {
			t.Fatalf("review.Run(human): %v", err)
		}
		if res.Verdict.Kind != model.VerdictFindings || res.Verdict.Findings != 1 || !res.Verdict.NonBlocking {
			t.Fatalf("Verdict = %+v, want findings=1 non_blocking=true", res.Verdict)
		}
		if res.EventPosted != "COMMENT" {
			t.Fatalf("EventPosted = %q, want COMMENT", res.EventPosted)
		}
		if len(fg.Submitted) != 1 || !fg.Submitted[0].Verdict.NonBlocking {
			t.Fatalf("expected 1 submitted non-blocking review, got %+v", fg.Submitted)
		}
		if !prompt.IsAutomatedReview(fg.Submitted[0].Body) || strings.Contains(fg.Submitted[0].Body, "<!--") {
			t.Fatalf("unexpected non-blocking body:\n%s", fg.Submitted[0].Body)
		}
		if res.CheckRunPosted || len(fg.CheckRuns) != 0 {
			t.Fatalf("expected no check runs for human account, got posted=%v runs=%+v", res.CheckRunPosted, fg.CheckRuns)
		}
		assertRunCleanup(t, matRoot, cloneRoot)
	})
}

func TestRunInlineDiffCommentsAndSummaryFallback(t *testing.T) {
	t.Run("anchored_and_unanchored_findings", func(t *testing.T) {
		bareDir, headSHA := initReviewBareFixture(t)
		tmp := t.TempDir()
		cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")

		fg := newReviewFakeForge(model.PullRequest{
			Number: 7, Title: "Inline comments", Author: "pr-author", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
		})
		rawReview := strings.Join([]string{
			"AUTO-REVIEW-BEGIN",
			"**2 findings.** — inline and PR-level issues.",
			"",
			"1. `src/app.go:3` return value mismatch.",
			"2. PR description omits rollout plan.",
			"",
			"<details><summary>Read: 2 closely</summary>",
			"",
			"| how | files |",
			"|---|---|",
			"| closely | `src/app.go`, `pkg/a_test.go` |",
			"</details>",
		}, "\n")
		h := &harnesstest.FakeHarness{
			Out: harness.ReviewOutput{RawResult: rawReview, OutputTokens: 64, CostUSD: 0.02},
		}

		res, err := review.Run(context.Background(), review.RunRequest{
			Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
			Config: baseRunConfig(rtDir, true), Store: secret.NewMemoryStore(), Forge: fg, Harness: h,
		})
		if err != nil {
			t.Fatalf("review.Run: %v", err)
		}
		if res.Verdict.Kind != model.VerdictFindings || res.Verdict.Findings != 2 {
			t.Fatalf("unexpected Verdict: %+v", res.Verdict)
		}
		if len(fg.Submitted) != 1 || len(fg.CheckRuns) != 1 {
			t.Fatalf("submitted=%d checkRuns=%d, want 1/1", len(fg.Submitted), len(fg.CheckRuns))
		}

		sub := fg.Submitted[0]
		if len(sub.Comments) != 1 {
			t.Fatalf("len(sub.Comments) = %d, want 1: %+v", len(sub.Comments), sub.Comments)
		}
		c := sub.Comments[0]
		if c.Path != "src/app.go" || c.Line != 3 || c.Side != "RIGHT" || c.StartLine != 0 || c.StartSide != "" {
			t.Fatalf("inline comment = %+v, want src/app.go:3 RIGHT single-line", c)
		}
		if strings.HasPrefix(strings.TrimSpace(c.Body), "1. ") || !strings.Contains(c.Body, "return value mismatch.") {
			t.Errorf("unexpected inline comment body: %q", c.Body)
		}

		if !strings.Contains(sub.Body, "**2 findings.**") || !strings.Contains(sub.Body, "PR description omits rollout plan.") {
			t.Errorf("summary Body missing expected content:\n%s", sub.Body)
		}
		if strings.Contains(sub.Body, "return value mismatch.") {
			t.Errorf("summary Body should not duplicate inline finding:\n%s", sub.Body)
		}
		if !prompt.IsAutomatedReview(sub.Body) || strings.Contains(sub.Body, "<!--") {
			t.Fatalf("unexpected summary Body:\n%s", sub.Body)
		}

		if !strings.Contains(sub.FallbackBody, "return value mismatch.") || !strings.Contains(sub.FallbackBody, "PR description omits rollout plan.") {
			t.Errorf("FallbackBody missing full findings:\n%s", sub.FallbackBody)
		}
		if !prompt.IsAutomatedReview(sub.FallbackBody) || strings.Contains(sub.FallbackBody, "<!--") {
			t.Fatalf("unexpected FallbackBody:\n%s", sub.FallbackBody)
		}

		crSummary := fg.CheckRuns[0].Summary
		if !strings.Contains(crSummary, "return value mismatch.") || !strings.Contains(crSummary, "PR description omits rollout plan.") {
			t.Errorf("CheckRun.Summary missing full findings:\n%s", crSummary)
		}
		assertRunCleanup(t, matRoot, cloneRoot)
	})

	t.Run("clean_review_sends_empty_comments", func(t *testing.T) {
		bareDir, headSHA := initReviewBareFixture(t)
		tmp := t.TempDir()
		cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")

		fg := newReviewFakeForge(model.PullRequest{
			Number: 7, Title: "Clean PR", Author: "pr-author", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
		})
		h := &harnesstest.FakeHarness{
			Out: harness.ReviewOutput{RawResult: "AUTO-REVIEW-BEGIN\n**No findings.** — looks clean.\n", OutputTokens: 12},
		}

		if _, err := review.Run(context.Background(), review.RunRequest{
			Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
			Config: baseRunConfig(rtDir, false), Store: secret.NewMemoryStore(), Forge: fg, Harness: h,
		}); err != nil {
			t.Fatalf("review.Run(clean): %v", err)
		}
		if len(fg.Submitted) != 1 {
			t.Fatalf("len(Submitted) = %d, want 1", len(fg.Submitted))
		}
		if len(fg.Submitted[0].Comments) != 0 {
			t.Fatalf("clean review expected empty Comments, got %+v", fg.Submitted[0].Comments)
		}
		assertRunCleanup(t, matRoot, cloneRoot)
	})
}
