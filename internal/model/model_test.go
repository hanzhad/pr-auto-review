package model_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

func TestSentinelErrorsDistinctAndWrappable(t *testing.T) {
	errs := []struct {
		name string
		err  error
	}{
		{"ErrAuthFault", model.ErrAuthFault},
		{"ErrQuotaExhausted", model.ErrQuotaExhausted},
		{"ErrModelInvalid", model.ErrModelInvalid},
		{"ErrRateLimited", model.ErrRateLimited},
		{"ErrSecretNotFound", model.ErrSecretNotFound},
		{"ErrConfigInvalid", model.ErrConfigInvalid},
		{"ErrPerimeterFailed", model.ErrPerimeterFailed},
	}

	for i, tc := range errs {
		if tc.err == nil {
			t.Fatalf("%s must not be nil", tc.name)
		}
		if tc.err.Error() == "" {
			t.Fatalf("%s must have a non-empty message", tc.name)
		}
		wrapped := fmt.Errorf("context: %w", tc.err)
		if !errors.Is(wrapped, tc.err) {
			t.Fatalf("errors.Is failed for wrapped %s", tc.name)
		}
		for j, other := range errs {
			if i != j && errors.Is(tc.err, other.err) {
				t.Fatalf("%s unexpectedly matched %s", tc.name, other.err)
			}
		}
	}
}

func TestVerdictAndCIStateConstants(t *testing.T) {
	verdicts := []struct {
		kind model.VerdictKind
		want string
	}{
		{model.VerdictClean, "clean"},
		{model.VerdictFindings, "findings"},
		{model.VerdictSkippedLowRisk, "skipped_low_risk"},
		{model.VerdictSkippedGenerated, "skipped_generated"},
		{model.VerdictMalformed, "malformed"},
	}
	for _, tc := range verdicts {
		if string(tc.kind) != tc.want {
			t.Errorf("VerdictKind %q != %q", tc.kind, tc.want)
		}
	}

	ciStates := []struct {
		state model.CIState
		want  string
	}{
		{model.CISettled, "settled"},
		{model.CIPending, "pending"},
		{model.CIFailed, "failed"},
		{model.CIUnknown, "unknown"},
	}
	for _, tc := range ciStates {
		if string(tc.state) != tc.want {
			t.Errorf("CIState %q != %q", tc.state, tc.want)
		}
	}
}

func TestJSONContractsRoundTrip(t *testing.T) {
	http422 := 422
	snap := model.StatusSnapshot{
		Phase: "idle",
		Active: []model.ActiveReview{
			{
				Repo:      "acme/webapp",
				PR:        12,
				SHA:       "0123456789abcdef0123456789abcdef01234567",
				Model:     "sonnet",
				Lines:     42,
				StartedAt: "2026-12-17T00:00:00Z",
				TimeoutS:  900,
			},
		},
		Queued: []model.QueuedPR{
			{Repo: "acme/api", PR: 7},
		},
		IntervalS:  180,
		StartedAt:  "2026-12-17T00:00:00Z",
		LastTickAt: "2026-12-17T00:03:00Z",
		LastRepo:   "acme/webapp",
		LastPR:     12,
		Result:     "clean",
		FinishedAt: "2026-12-17T00:03:10Z",
		RateLimit: &model.RateLimitInfo{
			CoreRemaining:    4990,
			CoreLimit:        5000,
			CoreResetAt:      1797465600,
			GraphQLRemaining: 4999,
			GraphQLLimit:     5000,
			GraphQLResetAt:   1797465600,
			Throttled:        false,
		},
		TickErrors: map[string]model.TickError{
			"acme/api": {
				ErrorKind: "github_transient",
				Reason:    "502 bad gateway",
				At:        "2026-12-17T00:03:05Z",
			},
		},
		RecentResults: map[string]model.RecentResult{
			"acme/webapp#12": {
				SHA:        "0123456789abcdef0123456789abcdef01234567",
				Result:     "error",
				ErrorKind:  "github_rejected",
				HTTPStatus: &http422,
				Reason:     "unprocessable entity",
				Retryable:  false,
				Attempts:   1,
				At:         "2026-12-17T00:03:09Z",
			},
		},
		Faults: []model.HarnessFault{
			{
				Kind:      "model",
				Harness:   "agy",
				Model:     "helium",
				Reason:    "404 model not found",
				LatchedAt: "2026-12-17T00:02:00Z",
			},
		},
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal StatusSnapshot: %v", err)
	}
	var rawSnap map[string]any
	if err := json.Unmarshal(raw, &rawSnap); err != nil {
		t.Fatalf("unmarshal raw StatusSnapshot map: %v", err)
	}
	faultsList, ok := rawSnap["faults"].([]any)
	if !ok || len(faultsList) != 1 {
		t.Fatalf("expected 1 fault in JSON output: %s", raw)
	}
	faultObj, ok := faultsList[0].(map[string]any)
	if !ok {
		t.Fatalf("expected fault object in JSON output: %s", raw)
	}
	for _, want := range []struct{ field, val string }{
		{"kind", "model"},
		{"harness", "agy"},
		{"model", "helium"},
		{"reason", "404 model not found"},
		{"latched_at", "2026-12-17T00:02:00Z"},
	} {
		if got, _ := faultObj[want.field].(string); got != want.val {
			t.Fatalf("fault JSON field %q = %q, want %q", want.field, got, want.val)
		}
	}
	var decoded model.StatusSnapshot
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal StatusSnapshot: %v", err)
	}
	if decoded.Phase != snap.Phase || len(decoded.Active) != 1 || decoded.Active[0].PR != 12 {
		t.Fatalf("unexpected decoded StatusSnapshot: %+v", decoded)
	}
	if len(decoded.Faults) != 1 || decoded.Faults[0] != snap.Faults[0] {
		t.Fatalf("unexpected decoded Faults: %+v", decoded.Faults)
	}
	if decoded.RecentResults["acme/webapp#12"].HTTPStatus == nil || *decoded.RecentResults["acme/webapp#12"].HTTPStatus != 422 {
		t.Fatalf("unexpected HTTPStatus in RecentResults: %+v", decoded.RecentResults)
	}

	id := model.Identity{Login: "reviewer", IsApp: false}
	idRaw, err := json.Marshal(id)
	if err != nil {
		t.Fatalf("marshal Identity: %v", err)
	}
	var idMap map[string]any
	if err := json.Unmarshal(idRaw, &idMap); err != nil {
		t.Fatalf("unmarshal Identity: %v", err)
	}
	if _, hasAppSlug := idMap["app_slug"]; hasAppSlug {
		t.Errorf("Identity app_slug must be omitted when empty: %s", idRaw)
	}

	verdict := model.Verdict{Kind: model.VerdictFindings, Findings: 2, Summary: "found bugs"}
	verdictRaw, err := json.Marshal(verdict)
	if err != nil {
		t.Fatalf("marshal Verdict: %v", err)
	}
	var verdictOut model.Verdict
	if err := json.Unmarshal(verdictRaw, &verdictOut); err != nil || verdictOut != verdict {
		t.Fatalf("Verdict round-trip mismatch: got %+v err=%v", verdictOut, err)
	}
}

func TestDomainAndConfigTypes(t *testing.T) {
	now := time.Unix(1797465600, 0).UTC()
	pr := model.PullRequest{
		Number:      12,
		Title:       "fix: check nil",
		Body:        "Closes #14",
		Author:      "octocat",
		AuthorIsBot: false,
		IsDraft:     false,
		HeadSHA:     "0123456789abcdef0123456789abcdef01234567",
		HeadRef:     "fix/nil-check",
		BaseRef:     "main",
		UpdatedAt:   now,
		Labels:      []string{"bug"},
		Assignees:   []string{"octocat"},
	}
	rev := model.Review{
		ID:          1,
		Author:      "auto-review[bot]",
		CommitID:    pr.HeadSHA,
		State:       "APPROVED",
		Body:        "LGTM",
		SubmittedAt: now,
	}
	comment := model.Comment{
		ID:        2,
		Author:    "octocat",
		Path:      "main.go",
		Body:      "fixed",
		CreatedAt: now,
	}
	ci := model.CIStatus{
		State: model.CISettled,
		Items: []model.CICheckItem{{Name: "ci", Status: "completed", Conclusion: "success"}},
	}
	if pr.Number != 12 || rev.CommitID != pr.HeadSHA || comment.Path != "main.go" || ci.State != model.CISettled {
		t.Fatalf("unexpected domain state")
	}

	ciGate := true
	smallUnder := 120
	reviewAll := true
	selfReview := false
	skipBots := true
	publishCR := true

	cfg := model.Config{
		Version:        2,
		Interval:       "180s",
		Concurrency:    2,
		SlotsPerTick:   2,
		MemoryFloorMB:  1500,
		ReviewMemoryMB: 1024,
		Secrets: model.SecretsConfig{
			Mode:       "ram",
			RuntimeDir: "/run/auto-review",
			VPS: model.VPSConfig{
				Env:   map[string]string{"gh": "GH_TOKEN"},
				Files: map[string]string{"app": "/run/secrets/app.pem"},
			},
		},
		Auth: map[string]model.AuthProfile{
			"gh-app": {
				Kind:             "github-app",
				AppID:            101,
				InstallationID:   202,
				PrivateKeySecret: "gh-app-key",
				TokenSecret:      "gh-pat",
				BaseURL:          "https://api.github.com",
				Endpoint:         "https://api.linear.app/graphql",
				OAuth:            false,
				CommentOnly:      false,
			},
		},
		Defaults: model.DefaultsConfig{
			Forge:           "github",
			ForgeAuth:       "gh-app",
			Tracker:         "github-issues",
			TrackerAuth:     "gh-app",
			Harness:         "claude-code",
			HarnessAuth:     "claude-sub",
			Model:           "sonnet",
			SmallModel:      "haiku",
			SmallUnder:      100,
			ReviewAll:       false,
			SelfReview:      false,
			SkipBots:        true,
			SkipBranches:    []string{"release/*"},
			SkipLabels:      []string{"no-review"},
			SkipIfOnly:      []string{"*.md"},
			PlanOver:        1500,
			PlanOverFiles:   40,
			ReadBudget:      150000,
			Timeout:         "900s",
			CIGate:          &ciGate,
			PublishCheckRun: true,
			CheckRunName:    "auto-review",
		},
		Repos: []model.RepoConfig{
			{
				Repo:            "hanzhad/pr-auto-review",
				Paused:          false,
				PausedReason:    "",
				Forge:           "github",
				ForgeAuth:       "gh-app",
				Tracker:         "linear",
				TrackerAuth:     "linear-key",
				Harness:         "agy",
				HarnessAuth:     "agy-oauth",
				Model:           "pro",
				SmallModel:      "flash",
				SmallUnder:      &smallUnder,
				ReviewAll:       &reviewAll,
				SelfReview:      &selfReview,
				SkipBots:        &skipBots,
				SkipBranches:    []string{"wip/*"},
				SkipLabels:      []string{"no-review"},
				SkipIfOnly:      []string{"docs/**"},
				CIGate:          &ciGate,
				PublishCheckRun: &publishCR,
			},
		},
	}

	if cfg.Version != 2 || len(cfg.Repos) != 1 || cfg.Repos[0].Repo != "hanzhad/pr-auto-review" {
		t.Fatalf("unexpected Config value: %+v", cfg)
	}
	if cfg.Defaults.CIGate == nil || !*cfg.Defaults.CIGate || *cfg.Repos[0].SmallUnder != 120 {
		t.Fatalf("unexpected Config pointer overrides")
	}
}

func TestQuotaExhaustedError(t *testing.T) {
	wantRetry := 2*time.Hour + 30*time.Minute
	base := model.QuotaExhaustedError{
		RetryAfter: wantRetry,
		Message:    "quota exhausted; resets in 2h 30m",
	}
	var err error = base
	if err.Error() == "" {
		t.Fatal("QuotaExhaustedError.Error() must be non-empty")
	}
	wrapped := fmt.Errorf("execute: %w", err)
	if !errors.Is(wrapped, model.ErrQuotaExhausted) {
		t.Fatalf("errors.Is(wrapped, ErrQuotaExhausted) = false for %v", wrapped)
	}
	var got model.QuotaExhaustedError
	if !errors.As(wrapped, &got) {
		t.Fatalf("errors.As(wrapped, *QuotaExhaustedError) = false for %v", wrapped)
	}
	if got.RetryAfter != wantRetry {
		t.Fatalf("QuotaExhaustedError.RetryAfter = %v, want %v", got.RetryAfter, wantRetry)
	}
}
