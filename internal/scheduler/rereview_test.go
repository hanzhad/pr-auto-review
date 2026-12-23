package scheduler_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func newReReviewTestScheduler(t *testing.T, fg *forgetest.FakeForge, availMB *atomic.Int32, onRun func(review.RunRequest)) (*scheduler.Scheduler, model.Config) {
	t.Helper()
	rtDir := filepath.Join(t.TempDir(), "rt")
	st := secret.NewMemoryStore()
	if err := st.Set(context.Background(), "claude-oauth", []byte("oauth-rereview-tok-123456")); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	memFn := func() (int, bool) { return 16384, true }
	if availMB != nil {
		memFn = func() (int, bool) { return int(availMB.Load()), true }
	}
	sched := scheduler.New(scheduler.Options{
		Store:         st,
		AvailMemoryMB: memFn,
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return fg, nil
		},
		ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
			if onRun != nil {
				onRun(req)
			}
			return review.RunResult{
				Repo:        req.Repo,
				PR:          req.PR,
				HeadSHA:     "sha1",
				Model:       "sonnet",
				Verdict:     model.Verdict{Kind: model.VerdictClean},
				EventPosted: "APPROVE",
			}, nil
		},
	})
	return sched, testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})
}

func TestReReviewReviewCommentTriggerAndReaction(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	for _, assoc := range []string{"OWNER", "MEMBER", "COLLABORATOR"} {
		t.Run("trusted_"+assoc, func(t *testing.T) {
			fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
			fg.PRs = []model.PullRequest{{Number: 7, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t0}}
			fg.ReviewsByPR[7] = []model.Review{{
				ID:          10,
				Author:      "review-app[bot]",
				CommitID:    "sha1",
				State:       "CHANGES_REQUESTED",
				Body:        prompt.FormatReview("**Finding.** Missing nil check.", "sha1"),
				SubmittedAt: t0,
			}}
			fg.ReviewCommsByPR[7] = []model.Comment{{
				ID:                21,
				Author:            "reviewer",
				Path:              "internal/app.go",
				Line:              42,
				InReplyToID:       10,
				AuthorAssociation: assoc,
				Body:              "False positive, value is checked above. /re-review",
				CreatedAt:         t0.Add(time.Minute),
			}}

			var mu sync.Mutex
			var got []review.RunRequest
			sched, cfg := newReReviewTestScheduler(t, fg, nil, func(req review.RunRequest) {
				mu.Lock()
				got = append(got, req)
				mu.Unlock()
			})

			if _, err := sched.Tick(context.Background(), cfg); err != nil {
				t.Fatalf("Tick: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 || !got[0].ReReview || got[0].PR != 7 {
				t.Fatalf("got runs = %+v, want 1 re-review for PR #7", got)
			}
			wantReaction := forgetest.RecordedReaction{IsReviewComment: true, CommentID: 21, Reaction: "eyes"}
			fg.Mu.Lock()
			reactions := append([]forgetest.RecordedReaction(nil), fg.Reactions...)
			fg.Mu.Unlock()
			if len(reactions) != 1 || reactions[0] != wantReaction {
				t.Fatalf("reactions = %+v, want [%+v]", reactions, wantReaction)
			}
		})
	}

	t.Run("ignores_comment_not_strictly_after_latest_review", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
		fg.PRs = []model.PullRequest{{Number: 7, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t0}}
		fg.ReviewsByPR[7] = []model.Review{{
			ID:          10,
			Author:      "review-app[bot]",
			CommitID:    "sha1",
			State:       "CHANGES_REQUESTED",
			Body:        prompt.FormatReview("**Finding.** Issue.", "sha1"),
			SubmittedAt: t0,
		}}
		fg.ReviewCommsByPR[7] = []model.Comment{{
			ID:                22,
			Author:            "owner",
			AuthorAssociation: "OWNER",
			Body:              "/re-review",
			CreatedAt:         t0,
		}}

		var runs atomic.Int32
		sched, cfg := newReReviewTestScheduler(t, fg, nil, func(review.RunRequest) { runs.Add(1) })
		if _, err := sched.Tick(context.Background(), cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if runs.Load() != 0 || len(fg.Reactions) != 0 {
			t.Fatalf("expected 0 runs and 0 reactions, got runs=%d reactions=%+v", runs.Load(), fg.Reactions)
		}
	})
}

func TestReReviewIssueCommentAppMention(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		body string
	}{
		{name: "mention_without_slash", body: "@review-app re-review please check line 12"},
		{name: "mention_with_slash", body: "@review-app /re-review"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
			fg.PRs = []model.PullRequest{{Number: 9, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/y", BaseRef: "main", UpdatedAt: t0}}
			fg.ReviewsByPR[9] = []model.Review{{
				ID:          11,
				Author:      "review-app[bot]",
				CommitID:    "sha1",
				State:       "CHANGES_REQUESTED",
				Body:        prompt.FormatReview("**Finding.** Bug.", "sha1"),
				SubmittedAt: t0,
			}}
			fg.IssueCommsByPR[9] = []model.Comment{{
				ID:                31,
				Author:            "maintainer",
				AuthorAssociation: "MEMBER",
				Body:              tc.body,
				CreatedAt:         t0.Add(2 * time.Minute),
			}}

			var mu sync.Mutex
			var got []review.RunRequest
			sched, cfg := newReReviewTestScheduler(t, fg, nil, func(req review.RunRequest) {
				mu.Lock()
				got = append(got, req)
				mu.Unlock()
			})

			if _, err := sched.Tick(context.Background(), cfg); err != nil {
				t.Fatalf("Tick: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 || !got[0].ReReview {
				t.Fatalf("got runs = %+v, want 1 re-review", got)
			}
			wantReaction := forgetest.RecordedReaction{IsReviewComment: false, CommentID: 31, Reaction: "eyes"}
			fg.Mu.Lock()
			reactions := append([]forgetest.RecordedReaction(nil), fg.Reactions...)
			fg.Mu.Unlock()
			if len(reactions) != 1 || reactions[0] != wantReaction {
				t.Fatalf("reactions = %+v, want [%+v]", reactions, wantReaction)
			}
		})
	}
}

func TestReReviewPATSelfReviewLoopPreventionAndStates(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	t.Run("pat_commented_triggers_re_review", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "alice", IsApp: false})
		fg.PRs = []model.PullRequest{{Number: 5, Author: "alice", Assignees: []string{"alice"}, HeadSHA: "sha1", HeadRef: "feat/pat", BaseRef: "main", UpdatedAt: t0}}
		fg.ReviewsByPR[5] = []model.Review{{
			ID:          1,
			Author:      "alice",
			CommitID:    "sha1",
			State:       "COMMENTED",
			Body:        prompt.FormatReview("**Finding.** Check error.", "sha1"),
			SubmittedAt: t0,
		}}
		fg.IssueCommsByPR[5] = []model.Comment{{
			ID:                40,
			Author:            "alice",
			AuthorAssociation: "OWNER",
			Body:              "/re-review",
			CreatedAt:         t0.Add(time.Minute),
		}}

		var mu sync.Mutex
		var got []review.RunRequest
		sched, cfg := newReReviewTestScheduler(t, fg, nil, func(req review.RunRequest) {
			mu.Lock()
			got = append(got, req)
			mu.Unlock()
		})
		cfg.Defaults.SelfReview = true

		if _, err := sched.Tick(context.Background(), cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 || !got[0].ReReview {
			t.Fatalf("got runs = %+v, want 1 PAT re-review", got)
		}
		wantReaction := forgetest.RecordedReaction{IsReviewComment: false, CommentID: 40, Reaction: "eyes"}
		if len(fg.Reactions) != 1 || fg.Reactions[0] != wantReaction {
			t.Fatalf("reactions = %+v, want [%+v]", fg.Reactions, wantReaction)
		}
	})

	t.Run("ignores_automated_review_footer_comment", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "alice", IsApp: false})
		fg.PRs = []model.PullRequest{{Number: 5, Author: "alice", Assignees: []string{"alice"}, HeadSHA: "sha1", HeadRef: "feat/pat", BaseRef: "main", UpdatedAt: t0}}
		fg.ReviewsByPR[5] = []model.Review{{
			ID:          1,
			Author:      "alice",
			CommitID:    "sha1",
			State:       "COMMENTED",
			Body:        prompt.FormatReview("**Finding.** Check error.", "sha1"),
			SubmittedAt: t0,
		}}
		fg.IssueCommsByPR[5] = []model.Comment{{
			ID:                41,
			Author:            "alice",
			AuthorAssociation: "OWNER",
			Body:              "Please run /re-review\n\n---\n_Automated review._\n",
			CreatedAt:         t0.Add(time.Minute),
		}}

		var runs atomic.Int32
		sched, cfg := newReReviewTestScheduler(t, fg, nil, func(review.RunRequest) { runs.Add(1) })
		cfg.Defaults.SelfReview = true

		if _, err := sched.Tick(context.Background(), cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if runs.Load() != 0 || len(fg.Reactions) != 0 {
			t.Fatalf("expected automated comment to be ignored, got runs=%d reactions=%+v", runs.Load(), fg.Reactions)
		}
	})

	t.Run("approved_review_does_not_trigger", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
		fg.PRs = []model.PullRequest{{Number: 5, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/ok", BaseRef: "main", UpdatedAt: t0}}
		fg.ReviewsByPR[5] = []model.Review{{
			ID:          1,
			Author:      "review-app[bot]",
			CommitID:    "sha1",
			State:       "APPROVED",
			Body:        prompt.FormatReview("**No findings.**", "sha1"),
			SubmittedAt: t0,
		}}
		fg.IssueCommsByPR[5] = []model.Comment{{
			ID:                42,
			Author:            "owner",
			AuthorAssociation: "OWNER",
			Body:              "/re-review",
			CreatedAt:         t0.Add(time.Minute),
		}}

		var runs atomic.Int32
		sched, cfg := newReReviewTestScheduler(t, fg, nil, func(review.RunRequest) { runs.Add(1) })

		if _, err := sched.Tick(context.Background(), cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if runs.Load() != 0 || len(fg.Reactions) != 0 {
			t.Fatalf("expected APPROVED review to ignore /re-review, got runs=%d reactions=%+v", runs.Load(), fg.Reactions)
		}
	})
}

func TestReReviewUntrustedAuthorAssociationIgnored(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	for _, assoc := range []string{"NONE", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", ""} {
		t.Run("assoc_"+assoc, func(t *testing.T) {
			fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
			fg.PRs = []model.PullRequest{{Number: 8, Author: "ext", HeadSHA: "sha1", HeadRef: "feat/ext", BaseRef: "main", UpdatedAt: t0}}
			fg.ReviewsByPR[8] = []model.Review{{
				ID:          2,
				Author:      "review-app[bot]",
				CommitID:    "sha1",
				State:       "CHANGES_REQUESTED",
				Body:        prompt.FormatReview("**Finding.** Issue.", "sha1"),
				SubmittedAt: t0,
			}}
			fg.ReviewCommsByPR[8] = []model.Comment{{
				ID:                50,
				Author:            "ext",
				AuthorAssociation: assoc,
				Body:              "/re-review",
				CreatedAt:         t0.Add(time.Minute),
			}}

			var runs atomic.Int32
			sched, cfg := newReReviewTestScheduler(t, fg, nil, func(review.RunRequest) { runs.Add(1) })
			if _, err := sched.Tick(context.Background(), cfg); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			if runs.Load() != 0 || len(fg.Reactions) != 0 {
				t.Fatalf("untrusted assoc %q triggered run=%d reactions=%+v", assoc, runs.Load(), fg.Reactions)
			}
		})
	}
}

func TestReReviewIgnoresCodeFencesAndBlockquotes(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		body string
	}{
		{name: "backtick_fence", body: "Example:\n```markdown\n/re-review\n```\n"},
		{name: "tilde_fence", body: "Example:\n~~~\n/re-review\n~~~\n"},
		{name: "blockquote", body: "> /re-review\nNot invoking yet."},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
			fg.PRs = []model.PullRequest{{Number: 12, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/q", BaseRef: "main", UpdatedAt: t0}}
			fg.ReviewsByPR[12] = []model.Review{{
				ID:          3,
				Author:      "review-app[bot]",
				CommitID:    "sha1",
				State:       "CHANGES_REQUESTED",
				Body:        prompt.FormatReview("**Finding.** Issue.", "sha1"),
				SubmittedAt: t0,
			}}
			fg.ReviewCommsByPR[12] = []model.Comment{{
				ID:                60,
				Author:            "owner",
				AuthorAssociation: "OWNER",
				Body:              tc.body,
				CreatedAt:         t0.Add(time.Minute),
			}}

			var runs atomic.Int32
			sched, cfg := newReReviewTestScheduler(t, fg, nil, func(review.RunRequest) { runs.Add(1) })
			if _, err := sched.Tick(context.Background(), cfg); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			if runs.Load() != 0 || len(fg.Reactions) != 0 {
				t.Fatalf("quoted/fenced command %s triggered run=%d reactions=%+v", tc.name, runs.Load(), fg.Reactions)
			}
		})
	}
}

func TestReReviewPerSHACap(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
	fg.PRs = []model.PullRequest{{Number: 15, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/cap", BaseRef: "main", UpdatedAt: t0}}
	fg.ReviewsByPR[15] = []model.Review{
		{ID: 1, Author: "review-app[bot]", CommitID: "sha1", State: "CHANGES_REQUESTED", Body: prompt.FormatReview("**Finding.** 1", "sha1"), SubmittedAt: t0},
		{ID: 2, Author: "review-app[bot]", CommitID: "sha1", State: "CHANGES_REQUESTED", Body: prompt.FormatReview("**Finding.** 2", "sha1"), SubmittedAt: t0.Add(5 * time.Minute)},
		{ID: 3, Author: "review-app[bot]", CommitID: "sha1", State: "CHANGES_REQUESTED", Body: prompt.FormatReview("**Finding.** 3", "sha1"), SubmittedAt: t0.Add(10 * time.Minute)},
	}
	fg.ReviewCommsByPR[15] = []model.Comment{{
		ID:                70,
		Author:            "owner",
		AuthorAssociation: "OWNER",
		Body:              "/re-review",
		CreatedAt:         t0.Add(15 * time.Minute),
	}}

	var runs atomic.Int32
	sched, cfg := newReReviewTestScheduler(t, fg, nil, func(review.RunRequest) { runs.Add(1) })
	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if runs.Load() != 0 || len(fg.Reactions) != 0 {
		t.Fatalf("expected cap of 3 reviews on sha1 to block /re-review, got runs=%d reactions=%+v", runs.Load(), fg.Reactions)
	}
}

func TestReReviewDeferredOn304AndNoDoubleRun(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
	fg.ETag = `"e1"`
	fg.PRs = []model.PullRequest{{Number: 20, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/defer", BaseRef: "main", UpdatedAt: t0}}
	fg.ReviewsByPR[20] = []model.Review{{
		ID:          10,
		Author:      "review-app[bot]",
		CommitID:    "sha1",
		State:       "CHANGES_REQUESTED",
		Body:        prompt.FormatReview("**Finding.** Check.", "sha1"),
		SubmittedAt: t0,
	}}
	fg.ReviewCommsByPR[20] = []model.Comment{{
		ID:                80,
		Author:            "owner",
		AuthorAssociation: "OWNER",
		Body:              "/re-review",
		CreatedAt:         t0.Add(time.Minute),
	}}
	fg.CIBySHA["sha1"] = model.CIStatus{State: model.CIPending}

	var availMB atomic.Int32
	availMB.Store(16384)
	var mu sync.Mutex
	var got []review.RunRequest
	sched, cfg := newReReviewTestScheduler(t, fg, &availMB, func(req review.RunRequest) {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
	})

	// Tick 1: CI pending defers the re-review.
	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("Tick 1 expected 0 runs while CI pending, got %+v", got)
	}

	// Tick 2: 304 Not Modified with CI settled runs the deferred re-review.
	fg.Mu.Lock()
	fg.NotModified = true
	fg.CIBySHA["sha1"] = model.CIStatus{State: model.CISettled}
	fg.Mu.Unlock()
	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 2 (304): %v", err)
	}
	mu.Lock()
	runCountAfterTick2 := len(got)
	var firstReq review.RunRequest
	if runCountAfterTick2 > 0 {
		firstReq = got[0]
	}
	mu.Unlock()
	if runCountAfterTick2 != 1 || !firstReq.ReReview {
		t.Fatalf("Tick 2 expected 1 deferred re-review, got count=%d req=%+v", runCountAfterTick2, firstReq)
	}

	// Tick 3: subsequent 304 Not Modified does not double-run the same trigger.
	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 3 (304): %v", err)
	}
	mu.Lock()
	runCountAfterTick3 := len(got)
	mu.Unlock()
	if runCountAfterTick3 != 1 {
		t.Fatalf("Tick 3 expected no double-run (count=1), got %d", runCountAfterTick3)
	}
}

func TestReReviewReactionErrorIsBestEffort(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
	fg.ReactionErr = errors.New("reaction forbidden")
	fg.PRs = []model.PullRequest{{Number: 25, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/react", BaseRef: "main", UpdatedAt: t0}}
	fg.ReviewsByPR[25] = []model.Review{{
		ID:          10,
		Author:      "review-app[bot]",
		CommitID:    "sha1",
		State:       "CHANGES_REQUESTED",
		Body:        prompt.FormatReview("**Finding.** Check.", "sha1"),
		SubmittedAt: t0,
	}}
	fg.ReviewCommsByPR[25] = []model.Comment{{
		ID:                90,
		Author:            "owner",
		AuthorAssociation: "OWNER",
		Body:              "/re-review",
		CreatedAt:         t0.Add(time.Minute),
	}}

	var mu sync.Mutex
	var got []review.RunRequest
	sched, cfg := newReReviewTestScheduler(t, fg, nil, func(req review.RunRequest) {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
	})

	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick returned error despite best-effort reaction failure: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || !got[0].ReReview {
		t.Fatalf("expected re-review to succeed despite ReactionErr, got %+v", got)
	}
}

func TestReReviewAfterTreeEquivalentRebase(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	t.Run("commented_issue_comment_triggers_re_review", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
		fg.PRs = []model.PullRequest{{Number: 30, Author: "dev", HeadSHA: "sha2", HeadRef: "feat/rebase", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}}
		fg.CommitTrees["sha1"] = "tree-same"
		fg.CommitTrees["sha2"] = "tree-same"
		fg.ReviewsByPR[30] = []model.Review{{
			ID:          101,
			Author:      "review-app[bot]",
			CommitID:    "sha1",
			State:       "COMMENTED",
			Body:        prompt.FormatReview("**Finding.** Check boundary.", "sha1"),
			SubmittedAt: t0,
		}}
		fg.IssueCommsByPR[30] = []model.Comment{{
			ID:                201,
			Author:            "owner",
			AuthorAssociation: "OWNER",
			Body:              "/re-review",
			CreatedAt:         t0.Add(time.Minute),
		}}

		var mu sync.Mutex
		var got []review.RunRequest
		sched, cfg := newReReviewTestScheduler(t, fg, nil, func(req review.RunRequest) {
			mu.Lock()
			got = append(got, req)
			mu.Unlock()
		})

		if _, err := sched.Tick(context.Background(), cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 || !got[0].ReReview || got[0].PR != 30 {
			t.Fatalf("got runs = %+v, want 1 re-review for PR #30", got)
		}
		wantReaction := forgetest.RecordedReaction{IsReviewComment: false, CommentID: 201, Reaction: "eyes"}
		fg.Mu.Lock()
		reactions := append([]forgetest.RecordedReaction(nil), fg.Reactions...)
		fg.Mu.Unlock()
		if len(reactions) != 1 || reactions[0] != wantReaction {
			t.Fatalf("reactions = %+v, want [%+v]", reactions, wantReaction)
		}
	})

	t.Run("changes_requested_review_comment_triggers_re_review", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
		fg.PRs = []model.PullRequest{{Number: 31, Author: "dev", HeadSHA: "sha2", HeadRef: "feat/rebase", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}}
		fg.CommitTrees["sha1"] = "tree-same"
		fg.CommitTrees["sha2"] = "tree-same"
		fg.ReviewsByPR[31] = []model.Review{{
			ID:          102,
			Author:      "review-app[bot]",
			CommitID:    "sha1",
			State:       "CHANGES_REQUESTED",
			Body:        prompt.FormatReview("**Finding.** Missing guard.", "sha1"),
			SubmittedAt: t0,
		}}
		fg.ReviewCommsByPR[31] = []model.Comment{{
			ID:                202,
			Author:            "maintainer",
			AuthorAssociation: "MEMBER",
			Body:              "False positive after rebase. /re-review",
			CreatedAt:         t0.Add(2 * time.Minute),
		}}

		var mu sync.Mutex
		var got []review.RunRequest
		sched, cfg := newReReviewTestScheduler(t, fg, nil, func(req review.RunRequest) {
			mu.Lock()
			got = append(got, req)
			mu.Unlock()
		})

		if _, err := sched.Tick(context.Background(), cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 || !got[0].ReReview || got[0].PR != 31 {
			t.Fatalf("got runs = %+v, want 1 re-review for PR #31", got)
		}
		wantReaction := forgetest.RecordedReaction{IsReviewComment: true, CommentID: 202, Reaction: "eyes"}
		fg.Mu.Lock()
		reactions := append([]forgetest.RecordedReaction(nil), fg.Reactions...)
		fg.Mu.Unlock()
		if len(reactions) != 1 || reactions[0] != wantReaction {
			t.Fatalf("reactions = %+v, want [%+v]", reactions, wantReaction)
		}
	})

	t.Run("no_comment_skips", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
		fg.PRs = []model.PullRequest{{Number: 32, Author: "dev", HeadSHA: "sha2", HeadRef: "feat/rebase", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}}
		fg.CommitTrees["sha1"] = "tree-same"
		fg.CommitTrees["sha2"] = "tree-same"
		fg.ReviewsByPR[32] = []model.Review{{
			ID:          103,
			Author:      "review-app[bot]",
			CommitID:    "sha1",
			State:       "CHANGES_REQUESTED",
			Body:        prompt.FormatReview("**Finding.** Missing guard.", "sha1"),
			SubmittedAt: t0,
		}}

		var runs atomic.Int32
		sched, cfg := newReReviewTestScheduler(t, fg, nil, func(review.RunRequest) { runs.Add(1) })
		if _, err := sched.Tick(context.Background(), cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if runs.Load() != 0 || len(fg.Reactions) != 0 {
			t.Fatalf("expected 0 runs and 0 reactions, got runs=%d reactions=%+v", runs.Load(), fg.Reactions)
		}
	})

	t.Run("approved_review_skips", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
		fg.PRs = []model.PullRequest{{Number: 33, Author: "dev", HeadSHA: "sha2", HeadRef: "feat/rebase", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}}
		fg.CommitTrees["sha1"] = "tree-same"
		fg.CommitTrees["sha2"] = "tree-same"
		fg.ReviewsByPR[33] = []model.Review{{
			ID:          104,
			Author:      "review-app[bot]",
			CommitID:    "sha1",
			State:       "APPROVED",
			Body:        prompt.FormatReview("**No findings.**", "sha1"),
			SubmittedAt: t0,
		}}
		fg.IssueCommsByPR[33] = []model.Comment{{
			ID:                203,
			Author:            "owner",
			AuthorAssociation: "OWNER",
			Body:              "/re-review",
			CreatedAt:         t0.Add(time.Minute),
		}}

		var runs atomic.Int32
		sched, cfg := newReReviewTestScheduler(t, fg, nil, func(review.RunRequest) { runs.Add(1) })
		if _, err := sched.Tick(context.Background(), cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if runs.Load() != 0 || len(fg.Reactions) != 0 {
			t.Fatalf("expected 0 runs and 0 reactions for APPROVED review, got runs=%d reactions=%+v", runs.Load(), fg.Reactions)
		}
	})
}

func TestReReviewAfterBaseMergeOnly(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name            string
		state           string
		assoc           string
		isReviewComment bool
	}{
		{name: "changes_requested_issue_comment", state: "CHANGES_REQUESTED", assoc: "OWNER", isReviewComment: false},
		{name: "commented_review_comment", state: "COMMENTED", assoc: "COLLABORATOR", isReviewComment: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
			fg.PRs = []model.PullRequest{{Number: 40, Author: "dev", HeadSHA: "sha2", HeadRef: "feat/merge-base", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}}
			fg.BaseMerges["sha1..sha2"] = true
			fg.ReviewsByPR[40] = []model.Review{{
				ID:          110,
				Author:      "review-app[bot]",
				CommitID:    "sha1",
				State:       tc.state,
				Body:        prompt.FormatReview("**Finding.** Re-check logic.", "sha1"),
				SubmittedAt: t0,
			}}
			trigger := model.Comment{
				ID:                210,
				Author:            "reviewer",
				AuthorAssociation: tc.assoc,
				Body:              "/re-review",
				CreatedAt:         t0.Add(time.Minute),
			}
			if tc.isReviewComment {
				fg.ReviewCommsByPR[40] = []model.Comment{trigger}
			} else {
				fg.IssueCommsByPR[40] = []model.Comment{trigger}
			}

			var mu sync.Mutex
			var got []review.RunRequest
			sched, cfg := newReReviewTestScheduler(t, fg, nil, func(req review.RunRequest) {
				mu.Lock()
				got = append(got, req)
				mu.Unlock()
			})

			if _, err := sched.Tick(context.Background(), cfg); err != nil {
				t.Fatalf("Tick: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 || !got[0].ReReview || got[0].PR != 40 {
				t.Fatalf("got runs = %+v, want 1 re-review for PR #40", got)
			}
			wantReaction := forgetest.RecordedReaction{IsReviewComment: tc.isReviewComment, CommentID: 210, Reaction: "eyes"}
			fg.Mu.Lock()
			reactions := append([]forgetest.RecordedReaction(nil), fg.Reactions...)
			fg.Mu.Unlock()
			if len(reactions) != 1 || reactions[0] != wantReaction {
				t.Fatalf("reactions = %+v, want [%+v]", reactions, wantReaction)
			}
		})
	}
}

func TestReReviewAfterRebaseDeferredOn304(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
	fg.ETag = `"e2"`
	fg.PRs = []model.PullRequest{{Number: 50, Author: "dev", HeadSHA: "sha2", HeadRef: "feat/rebase-defer", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}}
	fg.CommitTrees["sha1"] = "tree-same"
	fg.CommitTrees["sha2"] = "tree-same"
	fg.ReviewsByPR[50] = []model.Review{{
		ID:          120,
		Author:      "review-app[bot]",
		CommitID:    "sha1",
		State:       "CHANGES_REQUESTED",
		Body:        prompt.FormatReview("**Finding.** Check.", "sha1"),
		SubmittedAt: t0,
	}}
	fg.ReviewCommsByPR[50] = []model.Comment{{
		ID:                220,
		Author:            "owner",
		AuthorAssociation: "OWNER",
		Body:              "/re-review",
		CreatedAt:         t0.Add(time.Minute),
	}}
	fg.CIBySHA["sha2"] = model.CIStatus{State: model.CIPending}

	var availMB atomic.Int32
	availMB.Store(16384)
	var mu sync.Mutex
	var got []review.RunRequest
	sched, cfg := newReReviewTestScheduler(t, fg, &availMB, func(req review.RunRequest) {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
	})

	// Tick 1: CI pending defers the re-review.
	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("Tick 1 expected 0 runs while CI pending, got %+v", got)
	}

	// Tick 2: 304 Not Modified with CI settled runs the deferred re-review.
	fg.Mu.Lock()
	fg.NotModified = true
	fg.CIBySHA["sha2"] = model.CIStatus{State: model.CISettled}
	fg.Mu.Unlock()
	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 2 (304): %v", err)
	}
	mu.Lock()
	runCountAfterTick2 := len(got)
	var firstReq review.RunRequest
	if runCountAfterTick2 > 0 {
		firstReq = got[0]
	}
	mu.Unlock()
	if runCountAfterTick2 != 1 || !firstReq.ReReview {
		t.Fatalf("Tick 2 expected 1 deferred re-review, got count=%d req=%+v", runCountAfterTick2, firstReq)
	}

	// Tick 3: subsequent 304 Not Modified does not double-run the same trigger.
	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 3 (304): %v", err)
	}
	mu.Lock()
	runCountAfterTick3 := len(got)
	mu.Unlock()
	if runCountAfterTick3 != 1 {
		t.Fatalf("Tick 3 expected no double-run (count=1), got %d", runCountAfterTick3)
	}
}
