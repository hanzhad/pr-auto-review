package scheduler_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

// Compile-time check for review.PrepareRequest.ModelOverride.
var _ = func() review.PrepareRequest {
	return review.PrepareRequest{ModelOverride: "sonnet"}
}

func routesTestConfig(rtDir string, routes []model.RouteConfig) model.Config {
	ciTrue := true
	return model.Config{
		Version:        2,
		Interval:       "60s",
		Concurrency:    1,
		SlotsPerTick:   4,
		MemoryFloorMB:  1500,
		ReviewMemoryMB: 1024,
		Secrets:        model.SecretsConfig{Mode: "ram", RuntimeDir: rtDir},
		Auth: map[string]model.AuthProfile{
			"app":           {Kind: "github-app", AppID: 1, InstallationID: 2, PrivateKeySecret: "app-key"},
			"agy_primary":   {Kind: "agy", TokenSecret: "agy-tok-1"},
			"agy_secondary": {Kind: "agy", TokenSecret: "agy-tok-2"},
			"cc_primary":    {Kind: "claude-code", TokenSecret: "cc-tok-1"},
		},
		Defaults: model.DefaultsConfig{
			Forge:      "github",
			ForgeAuth:  "app",
			Tracker:    "github-issues",
			Routes:     routes,
			Timeout:    "60s",
			CIGate:     &ciTrue,
			SkipLabels: []string{"no-review"},
		},
		Repos: []model.RepoConfig{{Repo: "acme/api"}},
	}
}

func TestSchedulerFallbackRoutes(t *testing.T) {
	ctx := context.Background()
	baseNow := time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC)

	seedStore := func(t *testing.T) secret.Store {
		t.Helper()
		st := secret.NewMemoryStore()
		for k, v := range map[string]string{
			"agy-tok-1": "agy-secret-one-123456",
			"agy-tok-2": "agy-secret-two-123456",
			"cc-tok-1":  "cc-secret-one-123456",
		} {
			if err := st.Set(ctx, k, []byte(v)); err != nil {
				t.Fatalf("store.Set(%s): %v", k, err)
			}
		}
		return st
	}

	t.Run("same_credential_model_fallback", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		st := seedStore(t)
		fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/1", BaseRef: "main", UpdatedAt: baseNow},
		}

		routes := []model.RouteConfig{
			{Harness: "agy", HarnessAuth: "agy_primary", Model: "sonnet"},
			{Harness: "agy", HarnessAuth: "agy_primary", Model: "flash"},
		}
		var mu sync.Mutex
		var tried []model.RouteConfig

		sched := scheduler.New(scheduler.Options{
			Store:         st,
			Now:           func() time.Time { return baseNow },
			AvailMemoryMB: func() (int, bool) { return 4096, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
				if req.Route == nil {
					t.Fatalf("expected req.Route to be populated")
				}
				mu.Lock()
				tried = append(tried, *req.Route)
				mu.Unlock()
				if req.Route.Model == "sonnet" {
					return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha1"}, model.QuotaExhaustedError{
						RetryAfter: 10 * time.Minute,
						Message:    "quota limit reached",
					}
				}
				return review.RunResult{
					Repo: req.Repo, PR: req.PR, HeadSHA: "sha1", Model: req.Route.EffectiveModel(),
					Verdict: model.Verdict{Kind: model.VerdictClean}, EventPosted: "APPROVE",
				}, nil
			},
		})

		snap, err := sched.Tick(ctx, routesTestConfig(rtDir, routes))
		if err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if len(tried) != 2 || tried[0].Model != "sonnet" || tried[1].Model != "flash" {
			t.Fatalf("unexpected tried routes: %+v", tried)
		}
		var found bool
		for _, cd := range snap.Cooldowns {
			if cd.Harness == "agy" && cd.HarnessAuth == "agy_primary" && cd.Model == "sonnet" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected snap.Cooldowns to contain (agy, agy_primary, sonnet), got %+v", snap.Cooldowns)
		}
	})

	t.Run("multi_credential_fallback", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		st := seedStore(t)
		fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/1", BaseRef: "main", UpdatedAt: baseNow},
		}

		routes := []model.RouteConfig{
			{Harness: "agy", HarnessAuth: "agy_primary", Model: "sonnet"},
			{Harness: "agy", HarnessAuth: "agy_primary", Model: "flash"},
			{Harness: "agy", HarnessAuth: "agy_secondary", Model: "sonnet"},
		}
		var mu sync.Mutex
		var tried []model.RouteConfig

		sched := scheduler.New(scheduler.Options{
			Store:         st,
			Now:           func() time.Time { return baseNow },
			AvailMemoryMB: func() (int, bool) { return 4096, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
				if req.Route == nil {
					t.Fatalf("expected req.Route to be populated")
				}
				mu.Lock()
				tried = append(tried, *req.Route)
				mu.Unlock()
				if req.Route.HarnessAuth == "agy_primary" {
					return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha1"}, fmt.Errorf("%w: token rejected", model.ErrAuthFault)
				}
				return review.RunResult{
					Repo: req.Repo, PR: req.PR, HeadSHA: "sha1", Model: req.Route.EffectiveModel(),
					Verdict: model.Verdict{Kind: model.VerdictClean}, EventPosted: "APPROVE",
				}, nil
			},
		})

		snap, err := sched.Tick(ctx, routesTestConfig(rtDir, routes))
		if err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if len(tried) != 2 || tried[0].HarnessAuth != "agy_primary" || tried[1].HarnessAuth != "agy_secondary" {
			t.Fatalf("expected route 1 (agy_primary/flash) to be skipped, tried = %+v", tried)
		}
		var foundFault bool
		for _, f := range snap.Faults {
			if f.HarnessAuth == "agy_primary" {
				foundFault = true
			}
		}
		if !foundFault {
			t.Fatalf("expected snap.Faults to contain HarnessAuth=agy_primary, got %+v", snap.Faults)
		}
	})

	t.Run("cross_harness_fallback", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		st := seedStore(t)
		fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/1", BaseRef: "main", UpdatedAt: baseNow},
		}

		routes := []model.RouteConfig{
			{Harness: "agy", HarnessAuth: "agy_primary", Model: "sonnet"},
			{Harness: "claude-code", HarnessAuth: "cc_primary", Model: "sonnet"},
		}
		var mu sync.Mutex
		var tried []model.RouteConfig

		sched := scheduler.New(scheduler.Options{
			Store:         st,
			Now:           func() time.Time { return baseNow },
			AvailMemoryMB: func() (int, bool) { return 4096, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
				if req.Route == nil {
					t.Fatalf("expected req.Route to be populated")
				}
				mu.Lock()
				tried = append(tried, *req.Route)
				mu.Unlock()
				if req.Route.Harness == "agy" {
					return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha1"}, fmt.Errorf("%w: model unsupported", model.ErrModelInvalid)
				}
				return review.RunResult{
					Repo: req.Repo, PR: req.PR, HeadSHA: "sha1", Model: req.Route.EffectiveModel(),
					Verdict: model.Verdict{Kind: model.VerdictClean}, EventPosted: "APPROVE",
				}, nil
			},
		})

		if _, err := sched.Tick(ctx, routesTestConfig(rtDir, routes)); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if len(tried) != 2 || tried[0].Harness != "agy" || tried[1].Harness != "claude-code" {
			t.Fatalf("unexpected cross-harness tried routes: %+v", tried)
		}
	})

	t.Run("cooldown_expiration", func(t *testing.T) {
		rtDir := filepath.Join(t.TempDir(), "rt")
		st := seedStore(t)
		now := baseNow
		fg := newFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.PRs = []model.PullRequest{
			{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/1", BaseRef: "main", UpdatedAt: now},
		}

		routes := []model.RouteConfig{
			{Harness: "agy", HarnessAuth: "agy_primary", Model: "sonnet"},
			{Harness: "agy", HarnessAuth: "agy_primary", Model: "flash"},
		}
		var mu sync.Mutex
		var tried []model.RouteConfig
		failFirstQuota := true

		sched := scheduler.New(scheduler.Options{
			Store:         st,
			Now:           func() time.Time { return now },
			AvailMemoryMB: func() (int, bool) { return 4096, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
				if req.Route == nil {
					t.Fatalf("expected req.Route to be populated")
				}
				mu.Lock()
				tried = append(tried, *req.Route)
				mu.Unlock()
				if failFirstQuota && req.Route.Model == "sonnet" {
					return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: fmt.Sprintf("sha%d", req.PR)}, model.QuotaExhaustedError{
						RetryAfter: 10 * time.Minute,
						Message:    "quota limit reached",
					}
				}
				return review.RunResult{
					Repo: req.Repo, PR: req.PR, HeadSHA: fmt.Sprintf("sha%d", req.PR), Model: req.Route.EffectiveModel(),
					Verdict: model.Verdict{Kind: model.VerdictClean}, EventPosted: "APPROVE",
				}, nil
			},
		})

		cfg := routesTestConfig(rtDir, routes)
		snap1, err := sched.Tick(ctx, cfg)
		if err != nil {
			t.Fatalf("Tick 1: %v", err)
		}
		if len(snap1.Cooldowns) != 1 {
			t.Fatalf("expected 1 cooldown after Tick 1, got %+v", snap1.Cooldowns)
		}

		// Advance clock past cooldown Until and enqueue PR #2.
		now = now.Add(11 * time.Minute)
		failFirstQuota = false
		mu.Lock()
		tried = nil
		mu.Unlock()
		fg.Mu.Lock()
		fg.PRs = append(fg.PRs, model.PullRequest{
			Number: 2, Author: "dev", HeadSHA: "sha2", HeadRef: "feat/2", BaseRef: "main", UpdatedAt: now,
		})
		fg.Mu.Unlock()

		snap2, err := sched.Tick(ctx, cfg)
		if err != nil {
			t.Fatalf("Tick 2: %v", err)
		}
		if len(tried) != 1 || tried[0].Model != "sonnet" {
			t.Fatalf("expected route 0 (sonnet) to be selected after expiry, tried = %+v", tried)
		}
		if len(snap2.Cooldowns) != 0 {
			t.Fatalf("expected snap2.Cooldowns empty after expiry, got %+v", snap2.Cooldowns)
		}
	})
}
