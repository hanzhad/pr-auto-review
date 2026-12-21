package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func newFakeForge(id model.Identity) *forgetest.FakeForge {
	fg := forgetest.NewFakeForge(id)
	fg.DefaultCI = model.CISettled
	return fg
}

func containsFold(items []string, target string) bool {
	for _, it := range items {
		if strings.EqualFold(it, target) {
			return true
		}
	}
	return false
}

func testConfig(rtDir string, repos ...model.RepoConfig) model.Config {
	ciTrue := true
	return model.Config{
		Version:        2,
		Interval:       "60s",
		Concurrency:    2,
		SlotsPerTick:   4,
		MemoryFloorMB:  1500,
		ReviewMemoryMB: 1024,
		Secrets:        model.SecretsConfig{Mode: "ram", RuntimeDir: rtDir},
		Auth: map[string]model.AuthProfile{
			"app":    {Kind: "github-app", AppID: 1, InstallationID: 2, PrivateKeySecret: "app-key"},
			"claude": {Kind: "claude-code", TokenSecret: "claude-oauth"},
		},
		Defaults: model.DefaultsConfig{
			Forge: "github", ForgeAuth: "app", Tracker: "github-issues",
			Harness: "claude-code", HarnessAuth: "claude", Model: "sonnet",
			Timeout: "60s", CIGate: &ciTrue, SkipLabels: []string{"no-review"},
		},
		Repos: repos,
	}
}

func markBody(t *testing.T, sha string, kind model.VerdictKind, findings int) string {
	t.Helper()
	body, err := prompt.FormatReviewWithMark("summary", sha, model.Verdict{Kind: kind, Findings: findings}, 1700000000)
	if err != nil {
		t.Fatalf("FormatReviewWithMark: %v", err)
	}
	return body
}

func TestSchedulerETag304ReuseCIPendingAndUpdatedAt(t *testing.T) {
	ctx := context.Background()
	t1 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)

	t.Run("304_reuses_snapshot_for_deferred_pending_transient_malformed_and_post_fault", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		st := secret.NewMemoryStore()
		if err := st.Set(ctx, "claude-oauth", []byte("oauth-token-one-123456")); err != nil {
			t.Fatalf("store.Set: %v", err)
		}

		fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.ETag = `"etag-1"`
		fg.RateLimit = model.RateLimitInfo{CoreLimit: 5000, CoreRemaining: 4990, CoreResetAt: 1700001000}
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "f1", BaseRef: "v2", UpdatedAt: t1},
			{Number: 2, Author: "dev", HeadSHA: "sha2", HeadRef: "f2", BaseRef: "v2", UpdatedAt: t1},
			{Number: 3, Author: "dev", HeadSHA: "sha3", HeadRef: "f3", BaseRef: "v2", UpdatedAt: t1},
			{Number: 4, Author: "dev", HeadSHA: "sha4", HeadRef: "f4", BaseRef: "v2", UpdatedAt: t1},
			{Number: 5, Author: "dev", HeadSHA: "sha5", HeadRef: "f5", BaseRef: "v2", UpdatedAt: t1},
		}
		fg.CIBySHA["sha1"] = model.CIStatus{State: model.CIPending}

		var availMB atomic.Int32
		availMB.Store(500) // Below MemoryFloorMB=1500 on tick 1.

		var mu sync.Mutex
		var reviewed []string
		pr2Attempt := 0
		pr3Attempt := 0

		sched := scheduler.New(scheduler.Options{
			Store:         st,
			AvailMemoryMB: func() (int, bool) { return int(availMB.Load()), true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
				mu.Lock()
				reviewed = append(reviewed, fmt.Sprintf("%s#%d", req.Repo, req.PR))
				mu.Unlock()
				switch req.PR {
				case 2:
					pr2Attempt++
					if pr2Attempt == 1 {
						return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha2"}, &forge.SubmitError{
							Kind: "github_transient", HTTPStatus: 502, Retryable: true, Message: "bad gateway",
						}
					}
				case 3:
					pr3Attempt++
					return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha3"}, fmt.Errorf("%w: unrecognized", review.ErrMalformedVerdict)
				}
				sha := fmt.Sprintf("sha%d", req.PR)
				fg.Mu.Lock()
				fg.ReviewsByPR[req.PR] = append(fg.ReviewsByPR[req.PR], model.Review{
					ID: int64(req.PR * 100), Author: "bot[bot]", CommitID: sha, State: "APPROVED",
					Body: markBody(t, sha, model.VerdictClean, 0),
				})
				fg.Mu.Unlock()
				return review.RunResult{
					Repo: req.Repo, PR: req.PR, HeadSHA: sha, Model: "sonnet",
					Verdict: model.Verdict{Kind: model.VerdictClean}, EventPosted: "APPROVE",
				}, nil
			},
		})

		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})
		cfg.SlotsPerTick = 3
		cfg.Concurrency = 1

		// Latch fault on PRs so tick 1 & 2 skip until secret rotates, or test memory floor first:
		// Tick 1: 200 OK, availMB=500 (<1500), zero reviews run.
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 1: %v", err)
		}
		mu.Lock()
		if len(reviewed) != 0 {
			mu.Unlock()
			t.Fatalf("expected 0 reviews under memory_floor_mb, got %v", reviewed)
		}
		mu.Unlock()

		// Latch fault before Tick 2; flip to 304 Not Modified and restore memory.
		fg.Mu.Lock()
		fg.NotModified = true
		fg.Mu.Unlock()
		availMB.Store(16384)
		if err := harness.LatchFault(rtDir, "claude-code", "sonnet", harness.CredKey("claude-oauth", st), "401 expired", st.Scrubber()); err != nil {
			t.Fatalf("LatchFault: %v", err)
		}
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 2 (304 + fault): %v", err)
		}
		mu.Lock()
		if len(reviewed) != 0 {
			mu.Unlock()
			t.Fatalf("expected 0 reviews while fault latched, got %v", reviewed)
		}
		mu.Unlock()

		// Rotate secret (clearing fault match), keep 304 Not Modified:
		// PR #1 is CIPending (postponed); PR #2 (transient fail), PR #3 (malformed #1), PR #4 run in 3 slots; PR #5 deferred by slots_per_tick=3.
		if err := st.Set(ctx, "claude-oauth", []byte("oauth-token-two-654321")); err != nil {
			t.Fatalf("rotate secret: %v", err)
		}
		snap3, err := sched.Tick(ctx, cfg)
		if err != nil {
			t.Fatalf("Tick 3 (304 post-fault): %v", err)
		}
		if fg.SubmitCalls != 0 {
			t.Fatalf("malformed verdict must not call SubmitReview directly, got %d", fg.SubmitCalls)
		}
		rr3, ok := snap3.RecentResults["acme/api#3"]
		if !ok || rr3.ErrorKind != "malformed_verdict" || !rr3.Retryable || rr3.Attempts != 1 {
			t.Fatalf("expected retryable attempt 1 for malformed_verdict, got %+v (ok=%v)", rr3, ok)
		}

		// Tick 4 (304): PR #1 CI becomes settled; PR #2 retries and succeeds; PR #3 retries (attempt 2 -> Retryable: false); PR #5 (deferred) runs.
		fg.Mu.Lock()
		fg.CIBySHA["sha1"] = model.CIStatus{State: model.CISettled}
		fg.Mu.Unlock()
		cfg.SlotsPerTick = 4
		snap4, err := sched.Tick(ctx, cfg)
		if err != nil {
			t.Fatalf("Tick 4 (304): %v", err)
		}
		fg.Mu.Lock()
		pr1GetCalls := fg.GetPRCallsByPR[1]
		pr1CICalls := fg.GetCICalls["sha1"]
		lastINM := fg.LastIfNoneMatch
		fg.Mu.Unlock()
		if lastINM != `"etag-1"` || pr1GetCalls == 0 || pr1CICalls < 2 {
			t.Fatalf("expected 304 CIPending re-check (If-None-Match=%q getPR=%d getCI=%d)", lastINM, pr1GetCalls, pr1CICalls)
		}
		rr3After := snap4.RecentResults["acme/api#3"]
		if rr3After.Attempts != 2 || rr3After.Retryable {
			t.Fatalf("expected malformed_verdict attempt 2 with Retryable=false, got %+v", rr3After)
		}

		// Tick 5 (304): PR #3 must NOT retry a 3rd time on the same HeadSHA.
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 5: %v", err)
		}
		if pr3Attempt != 2 {
			t.Fatalf("expected PR #3 capped at 2 attempts for sha3, got %d", pr3Attempt)
		}
		mu.Lock()
		revSnap := append([]string(nil), reviewed...)
		mu.Unlock()
		for _, want := range []string{"acme/api#1", "acme/api#2", "acme/api#3", "acme/api#4", "acme/api#5"} {
			if !containsFold(revSnap, want) {
				t.Fatalf("expected %s to be reviewed across ticks, got %v", want, revSnap)
			}
		}
	})

	t.Run("200_OK_updated_at_controls_list_reviews_and_dismissal", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		st := secret.NewMemoryStore()
		fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.ETag = `"etag-a"`
		fg.PRs = []model.PullRequest{{Number: 7, Author: "dev", HeadSHA: "sha7", HeadRef: "feat/x", BaseRef: "v2", UpdatedAt: t1}}
		fg.ReviewsByPR[7] = []model.Review{{ID: 1, Author: "bot[bot]", CommitID: "sha7", State: "APPROVED", Body: markBody(t, "sha7", model.VerdictClean, 0)}}

		var reviewsExecuted int
		sched := scheduler.New(scheduler.Options{
			Store:         st,
			AvailMemoryMB: func() (int, bool) { return 8192, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
				reviewsExecuted++
				return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha7", Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
			},
		})
		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

		// Tick 1: fetches ListReviews once and skips due to head_sha match.
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 1: %v", err)
		}
		// Tick 2: 200 OK with unchanged HeadSHA + UpdatedAt skips ListReviews.
		fg.Mu.Lock()
		fg.ETag = `"etag-b"`
		fg.Mu.Unlock()
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 2: %v", err)
		}
		fg.Mu.Lock()
		callsAfterUnchanged := fg.ListReviewCalls[7]
		fg.Mu.Unlock()
		if callsAfterUnchanged != 1 || reviewsExecuted != 0 {
			t.Fatalf("expected ListReviews=1 and reviewsExecuted=0 when UpdatedAt unchanged, got calls=%d exec=%d", callsAfterUnchanged, reviewsExecuted)
		}

		// Tick 3: 200 OK with moved UpdatedAt and DISMISSED review re-fetches ListReviews and triggers re-review.
		fg.Mu.Lock()
		fg.ETag = `"etag-c"`
		fg.PRs[0].UpdatedAt = t2
		fg.ReviewsByPR[7][0].State = "DISMISSED"
		fg.Mu.Unlock()
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 3: %v", err)
		}
		fg.Mu.Lock()
		callsAfterDismiss := fg.ListReviewCalls[7]
		fg.Mu.Unlock()
		if callsAfterDismiss != 2 || reviewsExecuted != 1 {
			t.Fatalf("expected ListReviews=2 and reviewsExecuted=1 after dismissal, got calls=%d exec=%d", callsAfterDismiss, reviewsExecuted)
		}
	})
}

func TestSchedulerDedupSkipGatesAndAssigneeFilter(t *testing.T) {
	ctx := context.Background()
	t1 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	t.Run("skip_gates_and_dedup", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		st := secret.NewMemoryStore()
		fg := newFakeForge(model.Identity{Login: "Alice", IsApp: false})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "s1", HeadRef: "f/1", BaseRef: "v2", UpdatedAt: t1, IsDraft: true, Assignees: []string{"alice"}},
			{Number: 2, Author: "dev", HeadSHA: "s2", HeadRef: "wip/skip", BaseRef: "v2", UpdatedAt: t1, Assignees: []string{"alice"}},
			{Number: 3, Author: "dev", HeadSHA: "s3", HeadRef: "f/3", BaseRef: "v2", UpdatedAt: t1, Labels: []string{"no-review"}, Assignees: []string{"alice"}},
			{Number: 4, Author: "dep[bot]", AuthorIsBot: true, HeadSHA: "s4", HeadRef: "f/4", BaseRef: "v2", UpdatedAt: t1, Assignees: []string{"alice"}},
			{Number: 5, Author: "alice", HeadSHA: "s5", HeadRef: "f/5", BaseRef: "v2", UpdatedAt: t1, Assignees: []string{"alice"}},
			{Number: 6, Author: "dev", HeadSHA: "s6", HeadRef: "f/6", BaseRef: "v2", UpdatedAt: t1, Assignees: []string{"alice"}},
			{Number: 7, Author: "dev", HeadSHA: "s7", HeadRef: "f/7", BaseRef: "v2", UpdatedAt: t1, Assignees: []string{"alice"}},
			{Number: 8, Author: "dev", HeadSHA: "s8new", HeadRef: "f/8", BaseRef: "v2", UpdatedAt: t1, Assignees: []string{"alice"}},
			{Number: 9, Author: "dev", HeadSHA: "s9", HeadRef: "f/9", BaseRef: "v2", UpdatedAt: t1, Assignees: []string{"alice"}},
			{Number: 10, Author: "dev", HeadSHA: "s10", HeadRef: "f/10", BaseRef: "v2", UpdatedAt: t1, Assignees: []string{"alice"}},
		}
		// #6: valid MachineMark at HeadSHA -> deduped.
		fg.ReviewsByPR[6] = []model.Review{{ID: 61, Author: "alice", CommitID: "s6", State: "COMMENTED", Body: markBody(t, "s6", model.VerdictClean, 0)}}
		// #7: legacy footer at HeadSHA -> deduped.
		fg.ReviewsByPR[7] = []model.Review{{ID: 71, Author: "ALICE", CommitID: "s7", State: "COMMENTED", Body: "Automated review. Not an approval."}}
		// #8: old review on s8old, OnlyBaseMergesSince(s8old..s8new) == true -> skipped.
		fg.ReviewsByPR[8] = []model.Review{{ID: 81, Author: "alice", CommitID: "s8old", State: "APPROVED", Body: markBody(t, "s8old", model.VerdictClean, 0)}}
		fg.BaseMerges["s8old..s8new"] = true
		// #9: CIFailed with ci_gate=true -> skipped.
		fg.CIBySHA["s9"] = model.CIStatus{State: model.CIFailed}
		// #10: prior malformed mark at s10 -> ignored in dedup, MUST be reviewed!
		fg.ReviewsByPR[10] = []model.Review{{ID: 101, Author: "alice", CommitID: "s10", State: "COMMENTED", Body: markBody(t, "s10", model.VerdictMalformed, 0)}}

		var mu sync.Mutex
		var gotPRs []int
		sched := scheduler.New(scheduler.Options{
			Store:         st,
			AvailMemoryMB: func() (int, bool) { return 8192, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
				mu.Lock()
				gotPRs = append(gotPRs, req.PR)
				mu.Unlock()
				return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "x", Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
			},
		})

		skipBots := true
		selfFalse := false
		cfg := testConfig(rtDir, model.RepoConfig{
			Repo:         "acme/api",
			SkipBranches: []string{"wip/*"},
			SkipLabels:   []string{"hold"}, // no-review must still be enforced!
			SkipBots:     &skipBots,
			SelfReview:   &selfFalse,
		})
		cfg.SlotsPerTick = 10

		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick(gates): %v", err)
		}
		if len(gotPRs) != 1 || gotPRs[0] != 10 {
			t.Fatalf("expected only PR #10 reviewed, got %v", gotPRs)
		}
		if fg.LastListOpts.Assignee != "Alice" {
			t.Fatalf("expected github-pat to filter by Assignee=Alice, got %q", fg.LastListOpts.Assignee)
		}

		// Flip self_review=true, ci_gate=false, review_all=true, OnlyBaseMergesSince=false -> #5, #8, #9 now run!
		gotPRs = nil
		selfTrue := true
		ciFalse := false
		revAll := true
		fg.Mu.Lock()
		fg.BaseMerges["s8old..s8new"] = false
		fg.Mu.Unlock()
		cfg.Repos[0].SelfReview = &selfTrue
		cfg.Repos[0].CIGate = &ciFalse
		cfg.Repos[0].ReviewAll = &revAll
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick(relaxed): %v", err)
		}
		if fg.LastListOpts.Assignee != "" {
			t.Fatalf("expected review_all=true to pass empty Assignee, got %q", fg.LastListOpts.Assignee)
		}
		if len(gotPRs) != 3 {
			t.Fatalf("expected PRs [5 8 9] reviewed, got %v", gotPRs)
		}
	})

	t.Run("github_app_leaves_assignee_empty", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		fg := newFakeForge(model.Identity{Login: "app[bot]", IsApp: true})
		sched := scheduler.New(scheduler.Options{
			Store: secret.NewMemoryStore(),
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
		})
		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick(app): %v", err)
		}
		if fg.LastListOpts.Assignee != "" {
			t.Fatalf("github-app must leave ListOptions.Assignee empty, got %q", fg.LastListOpts.Assignee)
		}
	})
}

func TestSchedulerRoundRobinCursorConcurrencyIsolationAndStatusLock(t *testing.T) {
	ctx := context.Background()
	t1 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	t.Run("persistent_round_robin_cursor", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		forges := map[string]*forgetest.FakeForge{}
		for i, repo := range []string{"acme/api", "acme/web", "other/lib"} {
			fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
			fg.PRs = []model.PullRequest{{Number: i + 1, Author: "dev", HeadSHA: fmt.Sprintf("sha-%d", i+1), HeadRef: "f", BaseRef: "v2", UpdatedAt: t1}}
			forges[repo] = fg
		}

		var order []string
		newSched := func() *scheduler.Scheduler {
			return scheduler.New(scheduler.Options{
				Store:         secret.NewMemoryStore(),
				AvailMemoryMB: func() (int, bool) { return 8192, true },
				ForgeFactory: func(_ context.Context, _ model.Config, repo model.RepoConfig, _ secret.Store) (forge.Forge, error) {
					return forges[repo.Repo], nil
				},
				ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
					order = append(order, req.Repo)
					return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "ok", Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
				},
			})
		}

		cfg := testConfig(rtDir,
			model.RepoConfig{Repo: "acme/api"},
			model.RepoConfig{Repo: "acme/web"},
			model.RepoConfig{Repo: "other/lib"},
		)
		cfg.SlotsPerTick = 1
		cfg.Concurrency = 1

		// Use a fresh Scheduler instance each tick to prove cursor persists in <runtime_dir>/cursor.
		for tick := 0; tick < 4; tick++ {
			if _, err := newSched().Tick(ctx, cfg); err != nil {
				t.Fatalf("Tick %d: %v", tick, err)
			}
		}
		want := []string{"acme/api", "acme/web", "other/lib", "acme/api"}
		if len(order) != len(want) {
			t.Fatalf("round-robin order = %v, want %v", order, want)
		}
		for i := range want {
			if order[i] != want[i] {
				t.Fatalf("round-robin order = %v, want %v", order, want)
			}
		}
		info, err := os.Lstat(filepath.Join(rtDir, "cursor"))
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("expected regular non-symlink cursor file, got info=%v err=%v", info, err)
		}
	})

	t.Run("bounded_concurrency_panic_isolation_and_atomic_status", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "s1", HeadRef: "f/1", BaseRef: "v2", UpdatedAt: t1},
			{Number: 2, Author: "dev", HeadSHA: "s2", HeadRef: "f/2", BaseRef: "v2", UpdatedAt: t1},
			{Number: 3, Author: "dev", HeadSHA: "s3", HeadRef: "f/3", BaseRef: "v2", UpdatedAt: t1},
			{Number: 4, Author: "dev", HeadSHA: "s4", HeadRef: "f/4", BaseRef: "v2", UpdatedAt: t1},
		}

		var inFlight, maxInFlight, entered atomic.Int32
		var observedActive atomic.Bool
		bothEntered := make(chan struct{})
		var bothOnce sync.Once
		tickCtx, tickCancel := context.WithTimeout(ctx, 5*time.Second)
		defer tickCancel()
		sched := scheduler.New(scheduler.Options{
			Store:         secret.NewMemoryStore(),
			AvailMemoryMB: func() (int, bool) { return 32768, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(runCtx context.Context, req review.RunRequest) (review.RunResult, error) {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inFlight.Add(-1)
				if entered.Add(1) >= 2 {
					bothOnce.Do(func() { close(bothEntered) })
				} else {
					select {
					case <-bothEntered:
					case <-runCtx.Done():
					}
				}

				if data, err := os.ReadFile(filepath.Join(rtDir, "status.json")); err == nil {
					var diskSnap model.StatusSnapshot
					if json.Unmarshal(data, &diskSnap) == nil && len(diskSnap.Active) > 0 {
						observedActive.Store(true)
					}
				}

				switch req.PR {
				case 1:
					panic("simulated worker panic")
				case 2:
					return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "s2"}, errors.New("simulated worker error")
				default:
					return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: fmt.Sprintf("s%d", req.PR), Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
				}
			},
		})

		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})
		cfg.Concurrency = 2
		cfg.SlotsPerTick = 4

		snap, err := sched.Tick(tickCtx, cfg)
		if err != nil {
			t.Fatalf("Tick(concurrency/panic): %v", err)
		}
		if maxInFlight.Load() != 2 {
			t.Fatalf("maxInFlight = %d, want 2", maxInFlight.Load())
		}
		if !observedActive.Load() {
			t.Fatal("expected status.json to record Active reviews during tick")
		}
		if len(snap.Active) != 0 {
			t.Fatalf("expected 0 active reviews after tick, got %+v", snap.Active)
		}
		if r3, ok := snap.RecentResults["acme/api#3"]; !ok || r3.Result != "clean" {
			t.Fatalf("expected PR #3 clean despite PR #1 panic and PR #2 error, got %+v (ok=%v)", r3, ok)
		}
		if r4, ok := snap.RecentResults["acme/api#4"]; !ok || r4.Result != "clean" {
			t.Fatalf("expected PR #4 clean, got %+v (ok=%v)", r4, ok)
		}
		if entries, err := os.ReadDir(rtDir); err == nil {
			for _, e := range entries {
				if strings.Contains(e.Name(), ".tmp") {
					t.Fatalf("leftover temp file in runtime_dir: %s", e.Name())
				}
			}
		}
	})

	t.Run("daemon_lock_and_read_status_liveness", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")

		// Missing status.json reports phase=stopped cleanly.
		initSnap, err := scheduler.ReadStatus(rtDir)
		if err != nil || initSnap.Phase != "stopped" || len(initSnap.Active) != 0 {
			t.Fatalf("ReadStatus(empty) = (%+v, %v), want stopped/empty", initSnap, err)
		}

		lock1, err := scheduler.AcquireDaemonLock(rtDir)
		if err != nil {
			t.Fatalf("AcquireDaemonLock(1): %v", err)
		}
		if lock2, err := scheduler.AcquireDaemonLock(rtDir); err == nil {
			_ = lock2.Close()
			t.Fatal("expected second AcquireDaemonLock to fail while lock1 is held")
		}

		stale := model.StatusSnapshot{
			Phase:  "running",
			Active: []model.ActiveReview{{Repo: "acme/api", PR: 7, SHA: "abc", Model: "sonnet"}},
		}
		raw, _ := json.Marshal(stale)
		if err := os.WriteFile(filepath.Join(rtDir, "status.json"), raw, 0o600); err != nil {
			t.Fatalf("write status.json: %v", err)
		}

		// While daemon.lock is held, active items remain visible.
		liveSnap, err := scheduler.ReadStatus(rtDir)
		if err != nil || liveSnap.Phase != "running" || len(liveSnap.Active) != 1 {
			t.Fatalf("ReadStatus(locked) = (%+v, %v), want running with 1 active", liveSnap, err)
		}

		// Once daemon.lock is released, ReadStatus reports phase="stopped" and clears stale active items.
		if err := lock1.Close(); err != nil {
			t.Fatalf("lock1.Close: %v", err)
		}
		stoppedSnap, err := scheduler.ReadStatus(rtDir)
		if err != nil || stoppedSnap.Phase != "stopped" || len(stoppedSnap.Active) != 0 {
			t.Fatalf("ReadStatus(unlocked) = (%+v, %v), want stopped with 0 active", stoppedSnap, err)
		}
	})
}

func TestSchedulerSkipsAgyLatchedFaultByResolvedModelID(t *testing.T) {
	ctx := context.Background()
	rtDir := filepath.Join(t.TempDir(), "rt")
	st := secret.NewMemoryStore()
	if err := st.Set(ctx, "agy-oauth", []byte("agy-oauth-one-123456")); err != nil {
		t.Fatalf("store.Set: %v", err)
	}

	fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
	fg.PRs = []model.PullRequest{
		{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "f/1", BaseRef: "v2", UpdatedAt: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)},
	}

	var dispatched atomic.Int32
	sched := scheduler.New(scheduler.Options{
		Store:         st,
		AvailMemoryMB: func() (int, bool) { return 8192, true },
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return fg, nil
		},
		ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
			dispatched.Add(1)
			return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha1", Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
		},
	})

	cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api", Harness: "agy", HarnessAuth: "agy", Model: "sonnet"})
	cfg.Auth["agy"] = model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}

	credKey := harness.CredKey("agy-oauth", st)
	if err := harness.LatchFault(rtDir, "agy", "claude-sonnet-5-5-medium", credKey, "auth failed", nil); err != nil {
		t.Fatalf("LatchFault: %v", err)
	}

	if _, err := sched.Tick(ctx, cfg); err != nil {
		t.Fatalf("Tick(faulted): %v", err)
	}
	if dispatched.Load() != 0 {
		t.Fatalf("expected 0 reviews dispatched while agy fault latched under resolved model ID, got %d", dispatched.Load())
	}

	// Secret rotation clears fault match and allows the post-fault PR to run.
	if err := st.Set(ctx, "agy-oauth", []byte("agy-oauth-two-654321")); err != nil {
		t.Fatalf("rotate secret: %v", err)
	}
	if _, err := sched.Tick(ctx, cfg); err != nil {
		t.Fatalf("Tick(rotated): %v", err)
	}
	if dispatched.Load() != 1 {
		t.Fatalf("expected 1 review dispatched after secret rotation, got %d", dispatched.Load())
	}
}

func TestSchedulerRepairSlice3Regressions(t *testing.T) {
	ctx, t1 := context.Background(), time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	newPR := func(n int) model.PullRequest {
		return model.PullRequest{Number: n, Author: "dev", HeadSHA: fmt.Sprintf("s%d", n), HeadRef: fmt.Sprintf("f/%d", n), BaseRef: "v2", UpdatedAt: t1}
	}
	newSched := func(forges map[string]*forgetest.FakeForge, rev func(context.Context, review.RunRequest) (review.RunResult, error)) *scheduler.Scheduler {
		return scheduler.New(scheduler.Options{
			Store: secret.NewMemoryStore(), AvailMemoryMB: func() (int, bool) { return 8192, true },
			ForgeFactory: func(_ context.Context, _ model.Config, r model.RepoConfig, _ secret.Store) (forge.Forge, error) {
				return forges[r.Repo], nil
			},
			ReviewFunc: rev,
		})
	}

	t.Run("execJob_timeout_escalation_4x", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{newPR(1)}
		sched := newSched(map[string]*forgetest.FakeForge{"acme/api": fg}, func(runCtx context.Context, req review.RunRequest) (review.RunResult, error) {
			dl, ok := runCtx.Deadline()
			if !ok {
				return review.RunResult{}, errors.New("expected runCtx deadline")
			}
			rem := time.Until(dl)
			if rem <= 2*time.Second || rem > 4*time.Second {
				return review.RunResult{}, fmt.Errorf("expected 4x deadline in (2s, 4s], got rem=%v", rem)
			}
			return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "s1", Verdict: model.Verdict{Kind: model.VerdictClean}}, runCtx.Err()
		})
		cfg := testConfig(filepath.Join(t.TempDir(), "rt"), model.RepoConfig{Repo: "acme/api"})
		cfg.Defaults.Timeout = "1s"
		if snap, err := sched.Tick(ctx, cfg); err != nil || snap.RecentResults["acme/api#1"].Result != "clean" {
			t.Fatalf("expected clean under 4x timeout, err=%v rr=%+v", err, snap.RecentResults["acme/api#1"])
		}
	})

	t.Run("non_retryable_submit_error_skips_while_review_failed_retries", func(t *testing.T) {
		fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.ETag, fg.PRs = `"etag-sr1"`, []model.PullRequest{newPR(1), newPR(2)}
		var pr1Calls, pr2Calls atomic.Int32
		sched := newSched(map[string]*forgetest.FakeForge{"acme/api": fg}, func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
			if req.PR == 1 {
				pr1Calls.Add(1)
				return review.RunResult{Repo: req.Repo, PR: 1, HeadSHA: "s1"}, &forge.SubmitError{Kind: "github_rejected", HTTPStatus: 422, Retryable: false}
			}
			if pr2Calls.Add(1) == 1 {
				return review.RunResult{Repo: req.Repo, PR: 2, HeadSHA: "s2"}, errors.New("plain review failure")
			}
			fg.Mu.Lock()
			fg.ReviewsByPR[2] = append(fg.ReviewsByPR[2], model.Review{ID: 21, Author: "bot[bot]", CommitID: "s2", State: "APPROVED", Body: markBody(t, "s2", model.VerdictClean, 0)})
			fg.Mu.Unlock()
			return review.RunResult{Repo: req.Repo, PR: 2, HeadSHA: "s2", Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
		})
		cfg := testConfig(filepath.Join(t.TempDir(), "rt"), model.RepoConfig{Repo: "acme/api"})
		snap1, err := sched.Tick(ctx, cfg)
		if err != nil {
			t.Fatalf("Tick 1: %v", err)
		}
		rr1, rr2 := snap1.RecentResults["acme/api#1"], snap1.RecentResults["acme/api#2"]
		if rr1.ErrorKind != "github_rejected" || rr1.Retryable || rr1.HTTPStatus == nil || *rr1.HTTPStatus != 422 || rr2.ErrorKind != "review_failed" || !rr2.Retryable {
			t.Fatalf("unexpected tick1 results rr1=%+v rr2=%+v", rr1, rr2)
		}
		fg.NotModified = true
		_, _ = sched.Tick(ctx, cfg)
		fg.NotModified, fg.ETag = false, `"etag-sr2"`
		if _, err := sched.Tick(ctx, cfg); err != nil || pr1Calls.Load() != 1 || pr2Calls.Load() != 2 {
			t.Fatalf("tick3 err=%v pr1Calls=%d (want 1) pr2Calls=%d (want 2)", err, pr1Calls.Load(), pr2Calls.Load())
		}
	})

	t.Run("invalidate_etags_preserves_malformed_cap_and_cursor", func(t *testing.T) {
		fgAPI, fgWEB := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true}), newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fgAPI.ETag, fgAPI.NotModified, fgAPI.PRs = `"etag-api"`, true, []model.PullRequest{newPR(11), newPR(12)}
		fgWEB.ETag, fgWEB.NotModified, fgWEB.PRs = `"etag-web"`, true, []model.PullRequest{newPR(21), newPR(22)}
		forges := map[string]*forgetest.FakeForge{"acme/api": fgAPI, "acme/web": fgWEB}
		var pr11Calls atomic.Int32
		var reviewed []string
		sched := newSched(forges, func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
			if req.PR == 11 {
				pr11Calls.Add(1)
				return review.RunResult{Repo: req.Repo, PR: 11, HeadSHA: "s11"}, fmt.Errorf("%w: bad", review.ErrMalformedVerdict)
			}
			fg, sha := forges[req.Repo], fmt.Sprintf("s%d", req.PR)
			fg.ReviewsByPR[req.PR] = append(fg.ReviewsByPR[req.PR], model.Review{ID: int64(req.PR), Author: "bot[bot]", CommitID: sha, State: "APPROVED", Body: markBody(t, sha, model.VerdictClean, 0)})
			reviewed = append(reviewed, fmt.Sprintf("%s#%d", req.Repo, req.PR))
			return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: sha, Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
		})
		cfg := testConfig(filepath.Join(t.TempDir(), "rt"), model.RepoConfig{Repo: "acme/api"}, model.RepoConfig{Repo: "acme/web"})
		cfg.SlotsPerTick, cfg.Concurrency = 1, 1
		for i := 0; i < 3; i++ {
			if _, err := sched.Tick(ctx, cfg); err != nil {
				t.Fatalf("Tick %d: %v", i+1, err)
			}
		}
		if fgAPI.LastIfNoneMatch != `"etag-api"` || fgWEB.LastIfNoneMatch != `"etag-web"` {
			t.Fatalf("expected 304 ETags, got api=%q web=%q", fgAPI.LastIfNoneMatch, fgWEB.LastIfNoneMatch)
		}
		sched.InvalidateETags()
		reviewed = nil
		snap4, err := sched.Tick(ctx, cfg)
		if err != nil || fgAPI.LastIfNoneMatch != "" || fgWEB.LastIfNoneMatch != "" || pr11Calls.Load() != 2 || snap4.RecentResults["acme/api#11"].Attempts != 2 {
			t.Fatalf("InvalidateETags failed: err=%v api=%q web=%q calls=%d rr=%+v", err, fgAPI.LastIfNoneMatch, fgWEB.LastIfNoneMatch, pr11Calls.Load(), snap4.RecentResults["acme/api#11"])
		}
		if len(reviewed) != 1 || reviewed[0] != "acme/web#22" {
			t.Fatalf("expected cursor preserved -> [acme/web#22], got %v", reviewed)
		}
	})
}

type skipTestForge struct {
	*forgetest.FakeForge
	skipMu       sync.Mutex
	treesBySHA   map[string]string
	treeErrBySHA map[string]error
	diffsByKey   map[string]string
	diffErrByKey map[string]error
	treeCalls    int
	diffCalls    int
}

func newSkipTestForge(id model.Identity) *skipTestForge {
	return &skipTestForge{
		FakeForge:    newFakeForge(id),
		treesBySHA:   map[string]string{},
		treeErrBySHA: map[string]error{},
		diffsByKey:   map[string]string{},
		diffErrByKey: map[string]error{},
	}
}

func (f *skipTestForge) GetCommitTree(_ context.Context, _, sha string) (string, error) {
	f.skipMu.Lock()
	defer f.skipMu.Unlock()
	f.treeCalls++
	if err, ok := f.treeErrBySHA[sha]; ok && err != nil {
		return "", err
	}
	return f.treesBySHA[sha], nil
}

func (f *skipTestForge) CompareDiff(_ context.Context, _, base, head string) (string, error) {
	f.skipMu.Lock()
	defer f.skipMu.Unlock()
	f.diffCalls++
	key := base + "..." + head
	if err, ok := f.diffErrByKey[key]; ok && err != nil {
		return "", err
	}
	return f.diffsByKey[key], nil
}

func (f *skipTestForge) counts() (trees, diffs int) {
	f.skipMu.Lock()
	defer f.skipMu.Unlock()
	return f.treeCalls, f.diffCalls
}

func markBodyOpts(t *testing.T, sha string, kind model.VerdictKind, findings int, opts ...prompt.MarkOption) string {
	t.Helper()
	body, err := prompt.FormatReviewWithMark("summary", sha, model.Verdict{Kind: kind, Findings: findings}, 1700000000, opts...)
	if err != nil {
		t.Fatalf("FormatReviewWithMark: %v", err)
	}
	return body
}

func TestSchedulerSkipUnchangedTreeAndPatchID(t *testing.T) {
	ctx := context.Background()
	t1 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)

	const (
		treeA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		treeB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	origDiff := strings.Join([]string{
		"diff --git a/app.go b/app.go",
		"index 1111111..2222222 100644",
		"--- a/app.go",
		"+++ b/app.go",
		"@@ -1,3 +1,4 @@",
		" package app",
		" ",
		"+// clean change",
		" func main() {}",
		"",
	}, "\n")
	rebasedDiff := strings.Join([]string{
		"diff --git a/app.go b/app.go",
		"index 3333333..4444444 100644",
		"--- a/app.go",
		"+++ b/app.go",
		"@@ -20,3 +20,4 @@",
		" package app",
		" ",
		"+// clean change",
		" func main() {}",
		"",
	}, "\n")
	changedDiff := strings.Join([]string{
		"diff --git a/app.go b/app.go",
		"index 3333333..5555555 100644",
		"--- a/app.go",
		"+++ b/app.go",
		"@@ -20,3 +20,4 @@",
		" package app",
		" ",
		"+// conflict modified change",
		" func main() {}",
		"",
	}, "\n")

	origPatchID, err := gitops.PatchID(ctx, origDiff)
	if err != nil || len(origPatchID) != 40 {
		t.Fatalf("gitops.PatchID(origDiff) = (%q, %v)", origPatchID, err)
	}

	newTestSched := func(fg forge.Forge, onReview func(review.RunRequest)) *scheduler.Scheduler {
		return scheduler.New(scheduler.Options{
			Store:         secret.NewMemoryStore(),
			AvailMemoryMB: func() (int, bool) { return 8192, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
				if onReview != nil {
					onReview(req)
				}
				return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "done", Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
			},
		})
	}

	t.Run("skip_matching_tree_unchanged_base_and_cache_app_and_human", func(t *testing.T) {
		identities := []struct {
			name      string
			id        model.Identity
			assignees []string
		}{
			{name: "github_app", id: model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true}},
			{name: "human_pat", id: model.Identity{Login: "alice", IsApp: false}, assignees: []string{"alice"}},
		}
		for _, tc := range identities {
			t.Run(tc.name, func(t *testing.T) {
				rtDir := filepath.Join(t.TempDir(), "rt")
				fg := newSkipTestForge(tc.id)
				fg.ETag = `"etag-tree-1"`
				fg.PRs = []model.PullRequest{
					{Number: 1, Author: "dev", HeadSHA: "sha_new", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t1, Assignees: tc.assignees},
				}
				fg.ReviewsByPR[1] = []model.Review{{
					ID: 10, Author: tc.id.Login, CommitID: "sha_old", State: "APPROVED",
					Body: markBodyOpts(t, "sha_old", model.VerdictClean, 0, prompt.WithTree(treeA), prompt.WithPatchID(origPatchID), prompt.WithBase("main")),
				}}
				fg.treesBySHA["sha_new"] = treeA

				var reviewed atomic.Int32
				sched := newTestSched(fg, func(review.RunRequest) { reviewed.Add(1) })
				cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 1: %v", err)
				}
				trees1, diffs1 := fg.counts()
				if reviewed.Load() != 0 || trees1 != 1 || diffs1 != 0 {
					t.Fatalf("Tick 1: reviewed=%d trees=%d diffs=%d, want 0/1/0", reviewed.Load(), trees1, diffs1)
				}

				// Tick 2 with unchanged (HeadSHA, UpdatedAt) must reuse prCache skipDecided without re-fetching tree/diff.
				fg.Mu.Lock()
				fg.ETag = `"etag-tree-2"`
				fg.Mu.Unlock()
				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 2: %v", err)
				}
				trees2, diffs2 := fg.counts()
				if reviewed.Load() != 0 || trees2 != 1 || diffs2 != 0 {
					t.Fatalf("Tick 2 (cached): reviewed=%d trees=%d diffs=%d, want 0/1/0", reviewed.Load(), trees2, diffs2)
				}
			})
		}
	})

	t.Run("no_skip_when_base_changed_retarget", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		fg := newSkipTestForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha_new", HeadRef: "feat/x", BaseRef: "release", UpdatedAt: t1},
		}
		fg.ReviewsByPR[1] = []model.Review{{
			ID: 10, Author: "bot[bot]", CommitID: "sha_old", State: "APPROVED",
			Body: markBodyOpts(t, "sha_old", model.VerdictClean, 0, prompt.WithTree(treeA), prompt.WithPatchID(origPatchID), prompt.WithBase("main")),
		}}
		fg.treesBySHA["sha_new"] = treeA
		fg.diffsByKey["release...sha_new"] = changedDiff

		var reviewed atomic.Int32
		sched := newTestSched(fg, func(review.RunRequest) { reviewed.Add(1) })
		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if reviewed.Load() != 1 {
			t.Fatalf("expected review when base retargeted main->release, got reviewed=%d", reviewed.Load())
		}
	})

	t.Run("skip_matching_patch_id_after_clean_rebase", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		fg := newSkipTestForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.ETag = `"etag-pid-1"`
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha_rebased", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t1},
		}
		fg.ReviewsByPR[1] = []model.Review{{
			ID: 10, Author: "bot[bot]", CommitID: "sha_old", State: "APPROVED",
			Body: markBodyOpts(t, "sha_old", model.VerdictClean, 0, prompt.WithTree(treeA), prompt.WithPatchID(origPatchID), prompt.WithBase("main")),
		}}
		fg.treesBySHA["sha_rebased"] = treeB
		fg.diffsByKey["main...sha_rebased"] = rebasedDiff

		var reviewed atomic.Int32
		sched := newTestSched(fg, func(review.RunRequest) { reviewed.Add(1) })
		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 1: %v", err)
		}
		trees1, diffs1 := fg.counts()
		if reviewed.Load() != 0 || trees1 != 1 || diffs1 != 1 {
			t.Fatalf("Tick 1: reviewed=%d trees=%d diffs=%d, want 0/1/1", reviewed.Load(), trees1, diffs1)
		}

		// Tick 2 reuses cached skipDecided.
		fg.Mu.Lock()
		fg.NotModified = true
		fg.Mu.Unlock()
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 2: %v", err)
		}
		trees2, diffs2 := fg.counts()
		if reviewed.Load() != 0 || trees2 != 1 || diffs2 != 1 {
			t.Fatalf("Tick 2 (cached): reviewed=%d trees=%d diffs=%d, want 0/1/1", reviewed.Load(), trees2, diffs2)
		}
	})

	t.Run("no_skip_on_changed_code_or_conflict_rebase", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		fg := newSkipTestForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha_changed", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t1},
		}
		fg.ReviewsByPR[1] = []model.Review{{
			ID: 10, Author: "bot[bot]", CommitID: "sha_old", State: "APPROVED",
			Body: markBodyOpts(t, "sha_old", model.VerdictClean, 0, prompt.WithTree(treeA), prompt.WithPatchID(origPatchID), prompt.WithBase("main")),
		}}
		fg.treesBySHA["sha_changed"] = treeB
		fg.diffsByKey["main...sha_changed"] = changedDiff

		var reviewed atomic.Int32
		sched := newTestSched(fg, func(review.RunRequest) { reviewed.Add(1) })
		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if reviewed.Load() != 1 {
			t.Fatalf("expected review on changed code/conflict rebase, got reviewed=%d", reviewed.Load())
		}
	})

	t.Run("no_skip_when_latest_automated_review_dismissed_and_resets_cache", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		fg := newSkipTestForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.ETag = `"etag-dis-1"`
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha_new", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t1},
		}
		fg.ReviewsByPR[1] = []model.Review{{
			ID: 10, Author: "bot[bot]", CommitID: "sha_old", State: "APPROVED",
			Body: markBodyOpts(t, "sha_old", model.VerdictClean, 0, prompt.WithTree(treeA), prompt.WithPatchID(origPatchID), prompt.WithBase("main")),
		}}
		fg.treesBySHA["sha_new"] = treeA

		var reviewed atomic.Int32
		sched := newTestSched(fg, func(review.RunRequest) { reviewed.Add(1) })
		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

		// Tick 1: skips on matching tree and caches skipDecided=true.
		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 1: %v", err)
		}
		if reviewed.Load() != 0 {
			t.Fatalf("Tick 1 expected skip, got reviewed=%d", reviewed.Load())
		}

		// Tick 2: UpdatedAt advances (!sameSnap) and a newer DISMISSED automated review exists;
		// older review #10 still matches treeA, but latest automated review is DISMISSED so it must NOT skip.
		fg.Mu.Lock()
		fg.ETag = `"etag-dis-2"`
		fg.PRs[0].UpdatedAt = t2
		fg.ReviewsByPR[1] = append(fg.ReviewsByPR[1], model.Review{
			ID: 11, Author: "bot[bot]", CommitID: "sha_mid", State: "DISMISSED",
			Body: markBodyOpts(t, "sha_mid", model.VerdictClean, 0, prompt.WithTree(treeA), prompt.WithPatchID(origPatchID), prompt.WithBase("main")),
		})
		fg.Mu.Unlock()

		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick 2: %v", err)
		}
		if reviewed.Load() != 1 {
			t.Fatalf("expected review after latest automated review DISMISSED (resetting skipDecided), got reviewed=%d", reviewed.Load())
		}
	})

	t.Run("legacy_mark_fallback_to_sha_and_only_base_merges", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		fg := newSkipTestForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "s1", HeadRef: "f/1", BaseRef: "main", UpdatedAt: t1},
			{Number: 2, Author: "dev", HeadSHA: "s2_new", HeadRef: "f/2", BaseRef: "main", UpdatedAt: t1},
			{Number: 3, Author: "dev", HeadSHA: "s3_new", HeadRef: "f/3", BaseRef: "main", UpdatedAt: t1},
		}
		// Legacy marks have no tree or patch_id.
		fg.ReviewsByPR[1] = []model.Review{{ID: 11, Author: "bot[bot]", CommitID: "s1", State: "APPROVED", Body: markBody(t, "s1", model.VerdictClean, 0)}}
		fg.ReviewsByPR[2] = []model.Review{{ID: 21, Author: "bot[bot]", CommitID: "s2_old", State: "APPROVED", Body: markBody(t, "s2_old", model.VerdictClean, 0)}}
		fg.ReviewsByPR[3] = []model.Review{{ID: 31, Author: "bot[bot]", CommitID: "s3_old", State: "APPROVED", Body: markBody(t, "s3_old", model.VerdictClean, 0)}}
		fg.BaseMerges["s2_old..s2_new"] = true
		fg.BaseMerges["s3_old..s3_new"] = false

		var mu sync.Mutex
		var gotPRs []int
		sched := newTestSched(fg, func(req review.RunRequest) {
			mu.Lock()
			gotPRs = append(gotPRs, req.PR)
			mu.Unlock()
		})
		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		trees, diffs := fg.counts()
		if trees != 0 || diffs != 0 {
			t.Fatalf("legacy marks must not call GetCommitTree/CompareDiff, got trees=%d diffs=%d", trees, diffs)
		}
		if len(gotPRs) != 1 || gotPRs[0] != 3 {
			t.Fatalf("expected only PR #3 reviewed, got %v", gotPRs)
		}
	})

	t.Run("fail_safe_on_forge_errors_and_empty_patch_id", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		fg := newSkipTestForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha_err_tree", HeadRef: "f/1", BaseRef: "main", UpdatedAt: t1},
			{Number: 2, Author: "dev", HeadSHA: "sha_err_diff", HeadRef: "f/2", BaseRef: "main", UpdatedAt: t1},
			{Number: 3, Author: "dev", HeadSHA: "sha_empty_diff", HeadRef: "f/3", BaseRef: "main", UpdatedAt: t1},
		}
		for _, n := range []int{1, 2, 3} {
			fg.ReviewsByPR[n] = []model.Review{{
				ID: int64(n * 10), Author: "bot[bot]", CommitID: fmt.Sprintf("old_%d", n), State: "APPROVED",
				Body: markBodyOpts(t, fmt.Sprintf("old_%d", n), model.VerdictClean, 0, prompt.WithTree(treeA), prompt.WithPatchID(origPatchID), prompt.WithBase("main")),
			}}
		}
		fg.treeErrBySHA["sha_err_tree"] = errors.New("github 500")
		fg.diffErrByKey["main...sha_err_tree"] = errors.New("github 406")
		fg.treesBySHA["sha_err_diff"] = treeB
		fg.diffErrByKey["main...sha_err_diff"] = errors.New("github 422")
		fg.treesBySHA["sha_empty_diff"] = treeB
		fg.diffsByKey["main...sha_empty_diff"] = ""

		var mu sync.Mutex
		var gotPRs []int
		sched := newTestSched(fg, func(req review.RunRequest) {
			mu.Lock()
			gotPRs = append(gotPRs, req.PR)
			mu.Unlock()
		})
		cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})
		cfg.SlotsPerTick = 4

		snap, err := sched.Tick(ctx, cfg)
		if err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if len(snap.TickErrors) != 0 {
			t.Fatalf("GetCommitTree/CompareDiff errors must fail safe without aborting pollRepo, got TickErrors=%+v", snap.TickErrors)
		}
		if len(gotPRs) != 3 {
			t.Fatalf("expected all 3 PRs reviewed on fail-safe errors/empty patch-id, got %v", gotPRs)
		}
	})
}
