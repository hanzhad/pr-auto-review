package review_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/harnesstest"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func nomarkRunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func nomarkInitBareFixture(t *testing.T, baseFiles, prFiles map[string]string) (bareDir, headSHA string) {
	t.Helper()
	seed := filepath.Join(t.TempDir(), "seed")
	nomarkRunGit(t, "", "init", "-b", "main", seed)
	nomarkRunGit(t, seed, "config", "user.name", "Test Bot")
	nomarkRunGit(t, seed, "config", "user.email", "bot@example.com")
	for rel, body := range baseFiles {
		full := filepath.Join(seed, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	nomarkRunGit(t, seed, "add", ".")
	nomarkRunGit(t, seed, "commit", "-m", "base")

	bareDir = filepath.Join(t.TempDir(), "origin.git")
	nomarkRunGit(t, "", "clone", "--bare", seed, bareDir)

	prDir := filepath.Join(t.TempDir(), "pr")
	nomarkRunGit(t, "", "clone", bareDir, prDir)
	nomarkRunGit(t, prDir, "config", "user.name", "Author")
	nomarkRunGit(t, prDir, "config", "user.email", "author@example.org")
	nomarkRunGit(t, prDir, "checkout", "-b", "feat/nomark")
	for rel, body := range prFiles {
		full := filepath.Join(prDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	nomarkRunGit(t, prDir, "add", ".")
	nomarkRunGit(t, prDir, "commit", "-m", "pr change")
	headSHA = nomarkRunGit(t, prDir, "rev-parse", "HEAD")
	nomarkRunGit(t, prDir, "push", "origin", "HEAD:refs/pull/7/head")
	return bareDir, headSHA
}

func nomarkBaseConfig(rtDir string, pubCheck bool) model.Config {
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

func assertNoMarkFooter(t *testing.T, label, body, headSHA string) {
	t.Helper()
	if strings.Contains(body, "<!-- auto-review:") || strings.Contains(body, "<!--") {
		t.Fatalf("%s must not contain hidden HTML comment marks:\n%s", label, body)
	}
	wantSuffix := "\n\n---\n_Automated review._ • Commit: " + headSHA[:7] + "\n"
	if !strings.HasSuffix(body, wantSuffix) {
		t.Fatalf("%s must end with minimal visible footer %q:\n%s", label, wantSuffix, body)
	}
	if !prompt.IsAutomatedReview(body) {
		t.Fatalf("%s must be recognized by prompt.IsAutomatedReview:\n%s", label, body)
	}
}

func TestRunNoMachineMarkAllVerdictsAndFallback(t *testing.T) {
	ctx := context.Background()
	defaultBase := map[string]string{
		"src/app.go": "package app\n\nfunc Value() int {\n\treturn 1\n}\n",
	}
	defaultPR := map[string]string{
		"src/app.go": "package app\n\nfunc Value() int {\n\treturn 2\n}\n",
	}

	cases := []struct {
		name            string
		identity        model.Identity
		prAuthor        string
		pubCheckRun     bool
		baseFiles       map[string]string
		prFiles         map[string]string
		skipIfOnly      []string
		rawReview       string
		wantKind        model.VerdictKind
		wantEvent       string
		wantCheckRun    bool
		wantConclusion  string
		wantInlineCount int
	}{
		{
			name:           "clean_github_app",
			identity:       model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true},
			prAuthor:       "pr-author",
			pubCheckRun:    true,
			baseFiles:      defaultBase,
			prFiles:        defaultPR,
			rawReview:      "AUTO-REVIEW-BEGIN\n**No findings.** — looks clean.\n",
			wantKind:       model.VerdictClean,
			wantEvent:      "APPROVE",
			wantCheckRun:   true,
			wantConclusion: "success",
		},
		{
			name:           "blocking_findings_github_app",
			identity:       model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true},
			prAuthor:       "pr-author",
			pubCheckRun:    true,
			baseFiles:      defaultBase,
			prFiles:        defaultPR,
			rawReview:      "AUTO-REVIEW-BEGIN\n**1 finding.** — bug found.\n\n1. PR description omits migration note.\n",
			wantKind:       model.VerdictFindings,
			wantEvent:      "REQUEST_CHANGES",
			wantCheckRun:   true,
			wantConclusion: "failure",
		},
		{
			name:           "non_blocking_findings_github_app",
			identity:       model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true},
			prAuthor:       "pr-author",
			pubCheckRun:    true,
			baseFiles:      defaultBase,
			prFiles:        defaultPR,
			rawReview:      "AUTO-REVIEW-BEGIN\n**2 non-blocking findings.** — minor notes.\n\n1. Add changelog line.\n2. Document flag default.\n",
			wantKind:       model.VerdictFindings,
			wantEvent:      "COMMENT",
			wantCheckRun:   true,
			wantConclusion: "neutral",
		},
		{
			name:           "non_blocking_findings_github_pat",
			identity:       model.Identity{Login: "alice", IsApp: false},
			prAuthor:       "bob",
			pubCheckRun:    false,
			baseFiles:      defaultBase,
			prFiles:        defaultPR,
			rawReview:      "AUTO-REVIEW-BEGIN\n**1 non-blocking finding.** — minor note.\n\n1. Add verification note.\n",
			wantKind:       model.VerdictFindings,
			wantEvent:      "COMMENT",
			wantCheckRun:   false,
			wantConclusion: "",
		},
		{
			name:           "skipped_low_risk_github_app",
			identity:       model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true},
			prAuthor:       "pr-author",
			pubCheckRun:    true,
			baseFiles:      map[string]string{"docs/guide.md": "# v1\n"},
			prFiles:        map[string]string{"docs/guide.md": "# v2\n"},
			skipIfOnly:     []string{"*.md", "docs/**"},
			wantKind:       model.VerdictSkippedLowRisk,
			wantEvent:      "COMMENT",
			wantCheckRun:   true,
			wantConclusion: "neutral",
		},
		{
			name:            "inline_findings_and_fallback_body",
			identity:        model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true},
			prAuthor:        "pr-author",
			pubCheckRun:     true,
			baseFiles:       defaultBase,
			prFiles:         defaultPR,
			rawReview:       "AUTO-REVIEW-BEGIN\n**2 findings.** — inline and PR-level.\n\n1. `src/app.go:4` return value changed unexpectedly.\n2. PR description omits rollout plan.\n",
			wantKind:        model.VerdictFindings,
			wantEvent:       "REQUEST_CHANGES",
			wantCheckRun:    true,
			wantConclusion:  "failure",
			wantInlineCount: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bareDir, headSHA := nomarkInitBareFixture(t, tc.baseFiles, tc.prFiles)
			tmp := t.TempDir()
			cloneRoot := filepath.Join(tmp, "clones")
			matRoot := filepath.Join(tmp, "mat")
			rtDir := filepath.Join(tmp, "rt")

			cfg := nomarkBaseConfig(rtDir, tc.pubCheckRun)
			cfg.Defaults.SkipIfOnly = tc.skipIfOnly

			fg := forgetest.NewFakeForge(tc.identity)
			fg.DefaultCI = model.CISettled
			fg.PR = model.PullRequest{
				Number:  7,
				Title:   tc.name,
				Author:  tc.prAuthor,
				HeadSHA: headSHA,
				HeadRef: "feat/nomark",
				BaseRef: "main",
			}
			h := &harnesstest.FakeHarness{
				Out: harness.ReviewOutput{RawResult: tc.rawReview, OutputTokens: 32, CostUSD: 0.01},
			}

			res, err := review.Run(ctx, review.RunRequest{
				Repo:         "acme/api",
				PR:           7,
				CloneRoot:    cloneRoot,
				RemoteURL:    bareDir,
				MaterialRoot: matRoot,
				Config:       cfg,
				Store:        secret.NewMemoryStore(),
				Forge:        fg,
				Harness:      h,
			})
			if err != nil {
				t.Fatalf("review.Run(%s): %v", tc.name, err)
			}
			if res.Verdict.Kind != tc.wantKind || res.EventPosted != tc.wantEvent {
				t.Fatalf("result kind=%q event=%q, want %q/%q", res.Verdict.Kind, res.EventPosted, tc.wantKind, tc.wantEvent)
			}
			if res.CheckRunPosted != tc.wantCheckRun || res.CheckConclusion != tc.wantConclusion {
				t.Fatalf("checkRun posted=%v conclusion=%q, want %v/%q", res.CheckRunPosted, res.CheckConclusion, tc.wantCheckRun, tc.wantConclusion)
			}
			if len(fg.Submitted) != 1 {
				t.Fatalf("len(Submitted) = %d, want 1", len(fg.Submitted))
			}

			sub := fg.Submitted[0]
			if sub.CommitID != headSHA {
				t.Fatalf("Submitted.CommitID = %q, want %q", sub.CommitID, headSHA)
			}
			assertNoMarkFooter(t, "Submitted.Body", sub.Body, headSHA)
			assertNoMarkFooter(t, "Submitted.FallbackBody", sub.FallbackBody, headSHA)

			if len(sub.Comments) != tc.wantInlineCount {
				t.Fatalf("len(Submitted.Comments) = %d, want %d (%+v)", len(sub.Comments), tc.wantInlineCount, sub.Comments)
			}
			if tc.wantInlineCount > 0 {
				if !strings.Contains(sub.FallbackBody, "return value changed unexpectedly.") {
					t.Fatalf("FallbackBody missing inline finding text:\n%s", sub.FallbackBody)
				}
			}
			if tc.wantCheckRun {
				if len(fg.CheckRuns) != 1 || fg.CheckRuns[0].Conclusion != tc.wantConclusion || fg.CheckRuns[0].HeadSHA != headSHA {
					t.Fatalf("unexpected CheckRuns: %+v", fg.CheckRuns)
				}
			} else if len(fg.CheckRuns) != 0 {
				t.Fatalf("expected 0 check runs, got %+v", fg.CheckRuns)
			}
		})
	}
}
