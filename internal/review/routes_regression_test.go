package review_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/harnesstest"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func TestRunAuthFaultEmptyTokenSecretDoesNotBlockSiblingProfile(t *testing.T) {
	ctx := context.Background()
	bareDir, headSHA := initReviewBareFixture(t)
	tmp := t.TempDir()
	cloneRoot, matRoot, rtDir := filepath.Join(tmp, "clones"), filepath.Join(tmp, "mat"), filepath.Join(tmp, "rt")
	store := secret.NewMemoryStore()

	routes := []model.RouteConfig{
		{Harness: "agy", HarnessAuth: "agy_primary", Model: "sonnet"},
		{Harness: "agy", HarnessAuth: "agy_secondary", Model: "sonnet"},
	}
	cfg := baseRunConfig(rtDir, true)
	cfg.Auth = map[string]model.AuthProfile{
		"agy_primary":   {Kind: "agy"},
		"agy_secondary": {Kind: "agy"},
	}
	cfg.Defaults.Harness = ""
	cfg.Defaults.HarnessAuth = ""
	cfg.Defaults.Model = ""
	cfg.Defaults.Routes = routes
	cfg.Repos = []model.RepoConfig{{Repo: "acme/api"}}

	fg := newReviewFakeForge(model.PullRequest{
		Number: 7, Title: "Fallback regression", Author: "dev", HeadSHA: headSHA, HeadRef: "feat/m7a-prep", BaseRef: "v2",
	})
	fg.PRs = []model.PullRequest{fg.PR}
	h := &harnesstest.FakeHarness{
		HarnessName: "agy",
		Store:       store,
		Err:         fmt.Errorf("%w: token rejected", model.ErrAuthFault),
	}

	route0 := routes[0]
	_, err := review.Run(ctx, review.RunRequest{
		Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir, MaterialRoot: matRoot,
		Config: cfg, Store: store, Forge: fg, Harness: h, Route: &route0,
	})
	if !errors.Is(err, model.ErrAuthFault) {
		t.Fatalf("expected ErrAuthFault, got %v", err)
	}

	legacyPath := filepath.Join(rtDir, "faults", "agy.json")
	if _, statErr := os.Stat(legacyPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no legacy fault file %s, stat err=%v", legacyPath, statErr)
	}
	if _, active, fErr := harness.ActiveFault(rtDir, "agy", "sonnet", ""); fErr != nil || active {
		t.Fatalf("ActiveFault(agy) = active=%v err=%v, want false", active, fErr)
	}
	if _, active, fErr := harness.ActiveAuthFault(rtDir, "agy_primary", "agy", ""); fErr != nil || !active {
		t.Fatalf("ActiveAuthFault(agy_primary) = active=%v err=%v, want true", active, fErr)
	}
	if _, active, fErr := harness.ActiveAuthFault(rtDir, "agy_secondary", "agy", ""); fErr != nil || active {
		t.Fatalf("ActiveAuthFault(agy_secondary) = active=%v err=%v, want false", active, fErr)
	}

	var tried []model.RouteConfig
	sched := scheduler.New(scheduler.Options{
		Store:         store,
		Now:           func() time.Time { return time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC) },
		AvailMemoryMB: func() (int, bool) { return 4096, true },
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return fg, nil
		},
		ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
			if req.Route == nil {
				t.Fatalf("expected req.Route to be set")
			}
			tried = append(tried, *req.Route)
			return review.RunResult{
				Repo: req.Repo, PR: req.PR, HeadSHA: headSHA, Model: req.Route.EffectiveModel(),
				Verdict: model.Verdict{Kind: model.VerdictClean}, EventPosted: "APPROVE",
			}, nil
		},
	})

	snap, err := sched.Tick(ctx, cfg)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if len(tried) != 1 || tried[0].HarnessAuth != "agy_secondary" {
		t.Fatalf("expected fallback to agy_secondary only, got tried=%+v", tried)
	}
	if len(snap.Faults) != 1 || snap.Faults[0].HarnessAuth != "agy_primary" {
		t.Fatalf("expected exactly one fault for agy_primary, got %+v", snap.Faults)
	}
}
