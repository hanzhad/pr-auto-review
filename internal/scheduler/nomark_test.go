package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type nomarkSkipForge struct {
	*forgetest.FakeForge
	mu           sync.Mutex
	treesBySHA   map[string]string
	treeErrBySHA map[string]error
	diffsByKey   map[string]string
	diffErrByKey map[string]error
	treeCalls    int
	diffCalls    int
}

func newNoMarkSkipForge(id model.Identity) *nomarkSkipForge {
	fg := forgetest.NewFakeForge(id)
	fg.DefaultCI = model.CISettled
	return &nomarkSkipForge{
		FakeForge:    fg,
		treesBySHA:   map[string]string{},
		treeErrBySHA: map[string]error{},
		diffsByKey:   map[string]string{},
		diffErrByKey: map[string]error{},
	}
}

func (f *nomarkSkipForge) GetCommitTree(_ context.Context, _, sha string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.treeCalls++
	if err, ok := f.treeErrBySHA[sha]; ok && err != nil {
		return "", err
	}
	return f.treesBySHA[sha], nil
}

func (f *nomarkSkipForge) CompareDiff(_ context.Context, _, base, head string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diffCalls++
	key := base + "..." + head
	if err, ok := f.diffErrByKey[key]; ok && err != nil {
		return "", err
	}
	return f.diffsByKey[key], nil
}

func (f *nomarkSkipForge) counts() (trees, diffs int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.treeCalls, f.diffCalls
}

func nomarkAutoBody(summary, sha string) string {
	short := sha
	if len(short) > 7 {
		short = short[:7]
	}
	return summary + "\n\n---\n_Automated review._ • Commit: " + short + "\n"
}

func nomarkSchedConfig(rtDir string, repos ...model.RepoConfig) model.Config {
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

func nomarkTestSched(fg forge.Forge, onReview func(review.RunRequest)) *scheduler.Scheduler {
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

func TestSchedulerNoMarkNativeReviewSkipAndCache(t *testing.T) {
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
		"+++ a/app.go",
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
		"+++ a/app.go",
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
		"+++ a/app.go",
		"@@ -20,3 +20,4 @@",
		" package app",
		" ",
		"+// modified during conflict resolution",
		" func main() {}",
		"",
	}, "\n")

	identities := []struct {
		name      string
		id        model.Identity
		assignees []string
	}{
		{name: "github_app", id: model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true}},
		{name: "human_pat", id: model.Identity{Login: "alice", IsApp: false}, assignees: []string{"alice"}},
	}

	t.Run("ignores_manual_human_comments_by_alice", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		fg := newNoMarkSkipForge(model.Identity{Login: "alice", IsApp: false})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "bob", HeadSHA: "sha_head_1", HeadRef: "feat/a", BaseRef: "main", UpdatedAt: t1, Assignees: []string{"alice"}},
		}
		fg.ReviewsByPR[1] = []model.Review{
			{
				ID:       10,
				Author:   "alice",
				CommitID: "sha_head_1",
				State:    "APPROVED",
				Body:     "LGTM! Manually checked the diff.",
			},
		}

		var reviewed atomic.Int32
		sched := nomarkTestSched(fg, func(review.RunRequest) { reviewed.Add(1) })
		cfg := nomarkSchedConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

		if _, err := sched.Tick(ctx, cfg); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if reviewed.Load() != 1 {
			t.Fatalf("manual human review by alice without _Automated review._ must not suppress review, got reviewed=%d", reviewed.Load())
		}
	})

	t.Run("skip_on_matching_tree_and_cache_skip_decided", func(t *testing.T) {
		for _, tc := range identities {
			t.Run(tc.name, func(t *testing.T) {
				rtDir := filepath.Join(t.TempDir(), "rt")
				fg := newNoMarkSkipForge(tc.id)
				fg.ETag = `"etag-nomark-tree-1"`
				fg.PRs = []model.PullRequest{
					{Number: 1, Author: "bob", HeadSHA: "sha_new_tree", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t1, Assignees: tc.assignees},
				}
				fg.ReviewsByPR[1] = []model.Review{{
					ID:       10,
					Author:   tc.id.Login,
					CommitID: "sha_old_tree",
					State:    "APPROVED",
					Body:     nomarkAutoBody("**No findings.**", "sha_old_tree"),
				}}
				fg.treesBySHA["sha_old_tree"] = treeA
				fg.treesBySHA["sha_new_tree"] = treeA

				var reviewed atomic.Int32
				sched := nomarkTestSched(fg, func(review.RunRequest) { reviewed.Add(1) })
				cfg := nomarkSchedConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 1: %v", err)
				}
				trees1, diffs1 := fg.counts()
				if reviewed.Load() != 0 || trees1 != 2 || diffs1 != 0 {
					t.Fatalf("Tick 1: reviewed=%d trees=%d diffs=%d, want 0/2/0", reviewed.Load(), trees1, diffs1)
				}

				// Tick 2 with unchanged snapshot must reuse cached skipDecided without re-fetching tree/diff.
				fg.Mu.Lock()
				fg.ETag = `"etag-nomark-tree-2"`
				fg.Mu.Unlock()
				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 2: %v", err)
				}
				trees2, diffs2 := fg.counts()
				if reviewed.Load() != 0 || trees2 != 2 || diffs2 != 0 {
					t.Fatalf("Tick 2 (cached): reviewed=%d trees=%d diffs=%d, want 0/2/0", reviewed.Load(), trees2, diffs2)
				}
			})
		}
	})

	t.Run("skip_on_matching_patch_id_after_clean_rebase", func(t *testing.T) {
		for _, tc := range identities {
			t.Run(tc.name, func(t *testing.T) {
				rtDir := filepath.Join(t.TempDir(), "rt")
				fg := newNoMarkSkipForge(tc.id)
				fg.ETag = `"etag-nomark-pid-1"`
				fg.PRs = []model.PullRequest{
					{Number: 1, Author: "bob", HeadSHA: "sha_rebased", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t1, Assignees: tc.assignees},
					{Number: 2, Author: "bob", HeadSHA: "sha_changed", HeadRef: "feat/y", BaseRef: "main", UpdatedAt: t1, Assignees: tc.assignees},
				}
				fg.ReviewsByPR[1] = []model.Review{{
					ID:       10,
					Author:   tc.id.Login,
					CommitID: "sha_old_1",
					State:    "APPROVED",
					Body:     nomarkAutoBody("**No findings.**", "sha_old_1"),
				}}
				fg.ReviewsByPR[2] = []model.Review{{
					ID:       20,
					Author:   tc.id.Login,
					CommitID: "sha_old_2",
					State:    "APPROVED",
					Body:     nomarkAutoBody("**No findings.**", "sha_old_2"),
				}}
				fg.treesBySHA["sha_old_1"] = treeA
				fg.treesBySHA["sha_rebased"] = treeB
				fg.diffsByKey["main...sha_old_1"] = origDiff
				fg.diffsByKey["main...sha_rebased"] = rebasedDiff

				fg.treesBySHA["sha_old_2"] = treeA
				fg.treesBySHA["sha_changed"] = treeB
				fg.diffsByKey["main...sha_old_2"] = origDiff
				fg.diffsByKey["main...sha_changed"] = changedDiff

				var mu sync.Mutex
				var gotPRs []int
				sched := nomarkTestSched(fg, func(req review.RunRequest) {
					mu.Lock()
					gotPRs = append(gotPRs, req.PR)
					mu.Unlock()
				})
				cfg := nomarkSchedConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 1: %v", err)
				}
				if len(gotPRs) != 1 || gotPRs[0] != 2 {
					t.Fatalf("expected PR #1 skipped by patch_id and only PR #2 reviewed, got %v", gotPRs)
				}

				trees1, diffs1 := fg.counts()
				fg.Mu.Lock()
				fg.NotModified = true
				fg.ReviewsByPR[2] = append(fg.ReviewsByPR[2], model.Review{
					ID: 21, Author: tc.id.Login, CommitID: "sha_changed", State: "APPROVED",
					Body: nomarkAutoBody("**No findings.**", "sha_changed"),
				})
				fg.Mu.Unlock()

				gotPRs = nil
				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 2: %v", err)
				}
				trees2, diffs2 := fg.counts()
				if len(gotPRs) != 0 || trees2 != trees1 || diffs2 != diffs1 {
					t.Fatalf("Tick 2 (cached): gotPRs=%v trees=%d->%d diffs=%d->%d", gotPRs, trees1, trees2, diffs1, diffs2)
				}
			})
		}
	})

	t.Run("fail_safe_on_404_tree_or_compare_diff_errors_and_empty_diff", func(t *testing.T) {
		for _, tc := range identities {
			t.Run(tc.name, func(t *testing.T) {
				rtDir := filepath.Join(t.TempDir(), "rt")
				fg := newNoMarkSkipForge(tc.id)
				fg.PRs = []model.PullRequest{
					{Number: 1, Author: "bob", HeadSHA: "head_1", HeadRef: "f/1", BaseRef: "main", UpdatedAt: t1, Assignees: tc.assignees},
					{Number: 2, Author: "bob", HeadSHA: "head_2", HeadRef: "f/2", BaseRef: "main", UpdatedAt: t1, Assignees: tc.assignees},
					{Number: 3, Author: "bob", HeadSHA: "head_3", HeadRef: "f/3", BaseRef: "main", UpdatedAt: t1, Assignees: tc.assignees},
				}
				for _, n := range []int{1, 2, 3} {
					oldSHA := fmt.Sprintf("old_%d", n)
					fg.ReviewsByPR[n] = []model.Review{{
						ID:       int64(n * 10),
						Author:   tc.id.Login,
						CommitID: oldSHA,
						State:    "APPROVED",
						Body:     nomarkAutoBody("**No findings.**", oldSHA),
					}}
				}

				// PR #1: GetCommitTree on lastSHA returns 404 (force-pushed/GC'd commit) and CompareDiff fails.
				fg.treeErrBySHA["old_1"] = errors.New("404 Not Found")
				fg.treesBySHA["head_1"] = treeA
				fg.diffErrByKey["main...old_1"] = errors.New("404 Not Found")
				fg.diffsByKey["main...head_1"] = origDiff

				// PR #2: trees differ and CompareDiff returns error.
				fg.treesBySHA["old_2"] = treeA
				fg.treesBySHA["head_2"] = treeB
				fg.diffErrByKey["main...head_2"] = errors.New("422 Unprocessable Entity")

				// PR #3: trees differ and CompareDiff returns empty diff.
				fg.treesBySHA["old_3"] = treeA
				fg.treesBySHA["head_3"] = treeB
				fg.diffsByKey["main...old_3"] = ""
				fg.diffsByKey["main...head_3"] = ""

				var mu sync.Mutex
				var gotPRs []int
				sched := nomarkTestSched(fg, func(req review.RunRequest) {
					mu.Lock()
					gotPRs = append(gotPRs, req.PR)
					mu.Unlock()
				})
				cfg := nomarkSchedConfig(rtDir, model.RepoConfig{Repo: "acme/api"})
				cfg.SlotsPerTick = 4

				snap, err := sched.Tick(ctx, cfg)
				if err != nil {
					t.Fatalf("Tick: %v", err)
				}
				if len(snap.TickErrors) != 0 {
					t.Fatalf("fail-safe skip errors must not abort pollRepo, got TickErrors=%+v", snap.TickErrors)
				}
				if len(gotPRs) != 3 {
					t.Fatalf("expected all 3 PRs reviewed on 404/error/empty-diff, got %v", gotPRs)
				}
			})
		}
	})

	t.Run("no_skip_when_latest_automated_review_dismissed", func(t *testing.T) {
		for _, tc := range identities {
			t.Run(tc.name, func(t *testing.T) {
				rtDir := filepath.Join(t.TempDir(), "rt")
				fg := newNoMarkSkipForge(tc.id)
				fg.ETag = `"etag-dis-nomark-1"`
				fg.PRs = []model.PullRequest{
					{Number: 1, Author: "bob", HeadSHA: "sha_new", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t1, Assignees: tc.assignees},
				}
				fg.ReviewsByPR[1] = []model.Review{{
					ID:       10,
					Author:   tc.id.Login,
					CommitID: "sha_old",
					State:    "APPROVED",
					Body:     nomarkAutoBody("**No findings.**", "sha_old"),
				}}
				fg.treesBySHA["sha_old"] = treeA
				fg.treesBySHA["sha_new"] = treeA

				var reviewed atomic.Int32
				sched := nomarkTestSched(fg, func(review.RunRequest) { reviewed.Add(1) })
				cfg := nomarkSchedConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 1: %v", err)
				}
				if reviewed.Load() != 0 {
					t.Fatalf("Tick 1 expected skip on matching tree, got reviewed=%d", reviewed.Load())
				}

				fg.Mu.Lock()
				fg.ETag = `"etag-dis-nomark-2"`
				fg.PRs[0].UpdatedAt = t2
				fg.ReviewsByPR[1] = append(fg.ReviewsByPR[1], model.Review{
					ID:       11,
					Author:   tc.id.Login,
					CommitID: "sha_mid",
					State:    "DISMISSED",
					Body:     nomarkAutoBody("**No findings.**", "sha_mid"),
				})
				fg.Mu.Unlock()

				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 2: %v", err)
				}
				if reviewed.Load() != 1 {
					t.Fatalf("expected review when latest automated review is DISMISSED even if older matched, got reviewed=%d", reviewed.Load())
				}
			})
		}
	})

	t.Run("bypasses_skip_when_base_ref_changes_between_ticks", func(t *testing.T) {
		for _, tc := range identities {
			t.Run(tc.name, func(t *testing.T) {
				rtDir := filepath.Join(t.TempDir(), "rt")
				fg := newNoMarkSkipForge(tc.id)
				fg.ETag = `"etag-base-1"`
				fg.PRs = []model.PullRequest{
					{Number: 1, Author: "bob", HeadSHA: "sha_new", HeadRef: "feat/x", BaseRef: "main", UpdatedAt: t1, Assignees: tc.assignees},
				}
				fg.ReviewsByPR[1] = []model.Review{{
					ID:       10,
					Author:   tc.id.Login,
					CommitID: "sha_old",
					State:    "APPROVED",
					Body:     nomarkAutoBody("**No findings.**", "sha_old"),
				}}
				fg.treesBySHA["sha_old"] = treeA
				fg.treesBySHA["sha_new"] = treeA

				var reviewed atomic.Int32
				sched := nomarkTestSched(fg, func(review.RunRequest) { reviewed.Add(1) })
				cfg := nomarkSchedConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

				// Tick 1: base is "main", tree matches -> skips and records baseRef in prCache.
				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 1: %v", err)
				}
				if reviewed.Load() != 0 {
					t.Fatalf("Tick 1 expected skip on matching tree, got reviewed=%d", reviewed.Load())
				}

				// Tick 2: PR base branch retargets from "main" to "release".
				// Even though tree(sha_old) == tree(sha_new) == treeA, base retarget must bypass skip.
				fg.Mu.Lock()
				fg.ETag = `"etag-base-2"`
				fg.PRs[0].BaseRef = "release"
				fg.PRs[0].UpdatedAt = t2
				fg.Mu.Unlock()

				if _, err := sched.Tick(ctx, cfg); err != nil {
					t.Fatalf("Tick 2: %v", err)
				}
				if reviewed.Load() != 1 {
					t.Fatalf("expected review when pr.BaseRef changes main->release between ticks, got reviewed=%d", reviewed.Load())
				}
			})
		}
	})
}
