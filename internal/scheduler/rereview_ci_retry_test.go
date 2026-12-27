package scheduler_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

var (
	testAppKeyOnce sync.Once
	testAppKeyPEM  []byte
	testAppKeyErr  error
)

func getTestAppKeyPEM(t *testing.T) []byte {
	t.Helper()
	testAppKeyOnce.Do(func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			testAppKeyErr = err
			return
		}
		testAppKeyPEM = pem.EncodeToMemory(&pem.Block{
			Type:  "RSA " + "PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key),
		})
	})
	if testAppKeyErr != nil {
		t.Fatalf("generate test RSA key: %v", testAppKeyErr)
	}
	return testAppKeyPEM
}

type ghMockCheckRun struct {
	Name       string
	Status     string
	Conclusion string
	AppSlug    string
}

type ghMockReaction struct {
	IsReviewComment bool
	CommentID       int64
	Content         string
}

type ghAppMockServer struct {
	mu             sync.Mutex
	appSlug        string
	etag           string
	notModified    bool
	pr             model.PullRequest
	reviews        []model.Review
	reviewComments []model.Comment
	issueComments  []model.Comment
	checkRuns      []ghMockCheckRun
	reactions      []ghMockReaction
	srv            *httptest.Server
}

func newGHAppMockServer(t *testing.T, appSlug string, pr model.PullRequest) *ghAppMockServer {
	t.Helper()
	m := &ghAppMockServer{
		appSlug: appSlug,
		etag:    `"gh-etag-1"`,
		pr:      pr,
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4999")
		w.Header().Set("X-RateLimit-Reset", "1900000000")

		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/app":
			_ = json.NewEncoder(w).Encode(map[string]any{"slug": m.appSlug})

		case r.Method == http.MethodPost && path == "/app/installations/2/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "inst-tok-rereview-test",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

		case r.Method == http.MethodGet && path == "/repos/acme/api/pulls":
			w.Header().Set("ETag", m.etag)
			if m.notModified && r.Header.Get("If-None-Match") == m.etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{m.rawPR()})

		case r.Method == http.MethodGet && path == fmt.Sprintf("/repos/acme/api/pulls/%d", m.pr.Number):
			_ = json.NewEncoder(w).Encode(m.rawPR())

		case r.Method == http.MethodGet && path == fmt.Sprintf("/repos/acme/api/pulls/%d/reviews", m.pr.Number):
			raw := make([]map[string]any, 0, len(m.reviews))
			for _, rv := range m.reviews {
				raw = append(raw, map[string]any{
					"id":           rv.ID,
					"user":         map[string]any{"login": rv.Author},
					"commit_id":    rv.CommitID,
					"state":        rv.State,
					"body":         rv.Body,
					"submitted_at": rv.SubmittedAt.UTC().Format(time.RFC3339),
				})
			}
			_ = json.NewEncoder(w).Encode(raw)

		case r.Method == http.MethodGet && path == fmt.Sprintf("/repos/acme/api/pulls/%d/comments", m.pr.Number):
			_ = json.NewEncoder(w).Encode(encodeMockComments(m.reviewComments))

		case r.Method == http.MethodGet && path == fmt.Sprintf("/repos/acme/api/issues/%d/comments", m.pr.Number):
			_ = json.NewEncoder(w).Encode(encodeMockComments(m.issueComments))

		case r.Method == http.MethodGet && path == "/repos/acme/api/actions/runs":
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []any{}})

		case r.Method == http.MethodGet && path == fmt.Sprintf("/repos/acme/api/commits/%s/check-runs", m.pr.HeadSHA):
			raw := make([]map[string]any, 0, len(m.checkRuns))
			for _, cr := range m.checkRuns {
				entry := map[string]any{
					"name":       cr.Name,
					"status":     cr.Status,
					"conclusion": cr.Conclusion,
				}
				if cr.AppSlug != "" {
					entry["app"] = map[string]any{"slug": cr.AppSlug}
				}
				raw = append(raw, entry)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"check_runs": raw})

		case r.Method == http.MethodGet && path == fmt.Sprintf("/repos/acme/api/commits/%s/status", m.pr.HeadSHA):
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "success", "statuses": []any{}})

		case r.Method == http.MethodPost && strings.HasPrefix(path, "/repos/acme/api/issues/comments/") && strings.HasSuffix(path, "/reactions"):
			m.recordReaction(w, r, path, "/repos/acme/api/issues/comments/", false)

		case r.Method == http.MethodPost && strings.HasPrefix(path, "/repos/acme/api/pulls/comments/") && strings.HasSuffix(path, "/reactions"):
			m.recordReaction(w, r, path, "/repos/acme/api/pulls/comments/", true)

		default:
			t.Errorf("unexpected GitHub API request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *ghAppMockServer) rawPR() map[string]any {
	return map[string]any{
		"number":     m.pr.Number,
		"title":      "test pr",
		"body":       "body",
		"draft":      m.pr.IsDraft,
		"updated_at": m.pr.UpdatedAt.UTC().Format(time.RFC3339),
		"user":       map[string]any{"login": m.pr.Author, "type": "User"},
		"head":       map[string]any{"sha": m.pr.HeadSHA, "ref": m.pr.HeadRef},
		"base":       map[string]any{"ref": m.pr.BaseRef},
		"labels":     []any{},
		"assignees":  []any{},
	}
}

func (m *ghAppMockServer) recordReaction(w http.ResponseWriter, r *http.Request, path, prefix string, isReview bool) {
	idStr := strings.TrimSuffix(strings.TrimPrefix(path, prefix), "/reactions")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var payload struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	m.reactions = append(m.reactions, ghMockReaction{
		IsReviewComment: isReview,
		CommentID:       id,
		Content:         payload.Content,
	})
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"id": len(m.reactions), "content": payload.Content})
}

func (m *ghAppMockServer) recordedReactions() []ghMockReaction {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ghMockReaction(nil), m.reactions...)
}

func encodeMockComments(comments []model.Comment) []map[string]any {
	raw := make([]map[string]any, 0, len(comments))
	for _, c := range comments {
		raw = append(raw, map[string]any{
			"id":                 c.ID,
			"user":               map[string]any{"login": c.Author},
			"path":               c.Path,
			"line":               c.Line,
			"in_reply_to_id":     c.InReplyToID,
			"author_association": c.AuthorAssociation,
			"body":               c.Body,
			"created_at":         c.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	return raw
}

func newGHAppScheduler(t *testing.T, mock *ghAppMockServer, checkRunName string, onRun func(review.RunRequest)) (*scheduler.Scheduler, model.Config) {
	t.Helper()
	ctx := context.Background()
	rtDir := filepath.Join(t.TempDir(), "rt")
	st := secret.NewMemoryStore()
	if err := st.Set(ctx, "app-key", getTestAppKeyPEM(t)); err != nil {
		t.Fatalf("store.Set(app-key): %v", err)
	}
	if err := st.Set(ctx, "claude-oauth", []byte("oauth-rereview-ci-123456")); err != nil {
		t.Fatalf("store.Set(claude-oauth): %v", err)
	}

	cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})
	appProf := cfg.Auth["app"]
	appProf.BaseURL = mock.srv.URL
	cfg.Auth["app"] = appProf
	cfg.Defaults.PublishCheckRun = true
	cfg.Defaults.CheckRunName = checkRunName

	fg, err := github.New(appProf, st, mock.srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	sched := scheduler.New(scheduler.Options{
		Store:         st,
		AvailMemoryMB: func() (int, bool) { return 16384, true },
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
				HeadSHA:     mock.pr.HeadSHA,
				Model:       "sonnet",
				Verdict:     model.Verdict{Kind: model.VerdictClean},
				EventPosted: "APPROVE",
			}, nil
		},
	})
	return sched, cfg
}

func TestReReviewCIGateIgnoresOwnFailedCheckRun(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name               string
		configCheckRunName string
		publishedCheckName string
	}{
		{
			name:               "default_check_run_name",
			configCheckRunName: "",
			publishedCheckName: "auto-review",
		},
		{
			name:               "custom_check_run_name",
			configCheckRunName: "custom-review-gate",
			publishedCheckName: "custom-review-gate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pr := model.PullRequest{Number: 7, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/ci", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}
			mock := newGHAppMockServer(t, "review-app", pr)
			mock.reviews = []model.Review{{
				ID:          10,
				Author:      "review-app[bot]",
				CommitID:    "sha1",
				State:       "CHANGES_REQUESTED",
				Body:        prompt.FormatReview("**Finding.** Missing nil check.", "sha1"),
				SubmittedAt: t0,
			}}
			mock.issueComments = []model.Comment{{
				ID:                21,
				Author:            "owner",
				AuthorAssociation: "OWNER",
				Body:              "/re-review",
				CreatedAt:         t0.Add(time.Minute),
			}}
			mock.checkRuns = []ghMockCheckRun{
				{Name: "ci", Status: "completed", Conclusion: "success", AppSlug: "github-actions"},
				{Name: tc.publishedCheckName, Status: "completed", Conclusion: "failure", AppSlug: "review-app"},
			}

			var mu sync.Mutex
			var got []review.RunRequest
			sched, cfg := newGHAppScheduler(t, mock, tc.configCheckRunName, func(req review.RunRequest) {
				mu.Lock()
				got = append(got, req)
				mu.Unlock()
			})

			if _, err := sched.Tick(context.Background(), cfg); err != nil {
				t.Fatalf("Tick: %v", err)
			}

			mu.Lock()
			runs := append([]review.RunRequest(nil), got...)
			mu.Unlock()
			if len(runs) != 1 || !runs[0].ReReview || runs[0].PR != 7 {
				t.Fatalf("got runs = %+v, want 1 re-review for PR #7", runs)
			}
			wantReaction := ghMockReaction{IsReviewComment: false, CommentID: 21, Content: "eyes"}
			reactions := mock.recordedReactions()
			if len(reactions) != 1 || reactions[0] != wantReaction {
				t.Fatalf("reactions = %+v, want [%+v]", reactions, wantReaction)
			}
		})
	}
}

func TestReReviewCIGateBlocksExternalFailedCheckRunEvenWithSameName(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	pr := model.PullRequest{Number: 7, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/ext-fail", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}
	mock := newGHAppMockServer(t, "review-app", pr)
	mock.reviews = []model.Review{{
		ID:          10,
		Author:      "review-app[bot]",
		CommitID:    "sha1",
		State:       "CHANGES_REQUESTED",
		Body:        prompt.FormatReview("**Finding.** Issue.", "sha1"),
		SubmittedAt: t0,
	}}
	mock.issueComments = []model.Comment{{
		ID:                22,
		Author:            "owner",
		AuthorAssociation: "OWNER",
		Body:              "/re-review",
		CreatedAt:         t0.Add(time.Minute),
	}}
	mock.checkRuns = []ghMockCheckRun{
		{Name: "ci", Status: "completed", Conclusion: "success", AppSlug: "github-actions"},
		{Name: "auto-review", Status: "completed", Conclusion: "failure", AppSlug: "github-actions"},
	}

	var mu sync.Mutex
	var got []review.RunRequest
	sched, cfg := newGHAppScheduler(t, mock, "", func(req review.RunRequest) {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
	})

	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	mu.Lock()
	runs := append([]review.RunRequest(nil), got...)
	mu.Unlock()
	if len(runs) != 0 || len(mock.recordedReactions()) != 0 {
		t.Fatalf("external failed check run named auto-review should skip re-review, got runs=%+v reactions=%+v", runs, mock.recordedReactions())
	}
}

func TestReReviewCIGateDefersWhileExternalCheckInProgressAlongsideOwnFailure(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	pr := model.PullRequest{Number: 7, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/pending", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}
	mock := newGHAppMockServer(t, "review-app", pr)
	mock.reviews = []model.Review{{
		ID:          10,
		Author:      "review-app[bot]",
		CommitID:    "sha1",
		State:       "CHANGES_REQUESTED",
		Body:        prompt.FormatReview("**Finding.** Issue.", "sha1"),
		SubmittedAt: t0,
	}}
	mock.issueComments = []model.Comment{{
		ID:                23,
		Author:            "owner",
		AuthorAssociation: "OWNER",
		Body:              "/re-review",
		CreatedAt:         t0.Add(time.Minute),
	}}
	mock.checkRuns = []ghMockCheckRun{
		{Name: "ci", Status: "in_progress", Conclusion: "", AppSlug: "github-actions"},
		{Name: "auto-review", Status: "completed", Conclusion: "failure", AppSlug: "review-app"},
	}

	var mu sync.Mutex
	var got []review.RunRequest
	sched, cfg := newGHAppScheduler(t, mock, "", func(req review.RunRequest) {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
	})

	// Tick 1: external CI is still in_progress, so re-review must defer.
	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	mu.Lock()
	tick1Count := len(got)
	mu.Unlock()
	if tick1Count != 0 || len(mock.recordedReactions()) != 0 {
		t.Fatalf("Tick 1 expected 0 runs and 0 reactions while external CI in_progress, got runs=%d reactions=%+v", tick1Count, mock.recordedReactions())
	}

	// Tick 2: external CI completes with success while own check run stays failed; 304 must run deferred re-review.
	mock.mu.Lock()
	mock.notModified = true
	mock.checkRuns = []ghMockCheckRun{
		{Name: "ci", Status: "completed", Conclusion: "success", AppSlug: "github-actions"},
		{Name: "auto-review", Status: "completed", Conclusion: "failure", AppSlug: "review-app"},
	}
	mock.mu.Unlock()

	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	mu.Lock()
	runs := append([]review.RunRequest(nil), got...)
	mu.Unlock()
	if len(runs) != 1 || !runs[0].ReReview || runs[0].PR != 7 {
		t.Fatalf("Tick 2 expected 1 deferred re-review for PR #7, got %+v", runs)
	}
	wantReaction := ghMockReaction{IsReviewComment: false, CommentID: 23, Content: "eyes"}
	reactions := mock.recordedReactions()
	if len(reactions) != 1 || reactions[0] != wantReaction {
		t.Fatalf("Tick 2 reactions = %+v, want [%+v]", reactions, wantReaction)
	}
}

func TestDismissedReviewRunsFreshReviewDespiteOwnFailedCheckRun(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	pr := model.PullRequest{Number: 8, Author: "dev", HeadSHA: "sha1", HeadRef: "feat/dismissed", BaseRef: "main", UpdatedAt: t0.Add(time.Minute)}
	mock := newGHAppMockServer(t, "review-app", pr)
	mock.reviews = []model.Review{{
		ID:          11,
		Author:      "review-app[bot]",
		CommitID:    "sha1",
		State:       "DISMISSED",
		Body:        prompt.FormatReview("**Finding.** Previous blocker.", "sha1"),
		SubmittedAt: t0,
	}}
	mock.checkRuns = []ghMockCheckRun{
		{Name: "ci", Status: "completed", Conclusion: "success", AppSlug: "github-actions"},
		{Name: "auto-review", Status: "completed", Conclusion: "failure", AppSlug: "review-app"},
	}

	var mu sync.Mutex
	var got []review.RunRequest
	sched, cfg := newGHAppScheduler(t, mock, "", func(req review.RunRequest) {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
	})

	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	mu.Lock()
	runs := append([]review.RunRequest(nil), got...)
	mu.Unlock()
	if len(runs) != 1 || runs[0].ReReview || runs[0].PR != 8 {
		t.Fatalf("expected 1 fresh review (ReReview=false) for dismissed PR #8, got %+v", runs)
	}
}

func TestReReviewRetriesAfterTwoMalformedVerdictFailures(t *testing.T) {
	baseTime := time.Now().UTC().Truncate(time.Second)
	var clockMu sync.Mutex
	curNow := baseTime

	rtDir := filepath.Join(t.TempDir(), "rt")
	st := secret.NewMemoryStore()
	if err := st.Set(context.Background(), "claude-oauth", []byte("oauth-malformed-tok-123456")); err != nil {
		t.Fatalf("store.Set: %v", err)
	}

	fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
	fg.PRs = []model.PullRequest{{
		Number:    55,
		Author:    "dev",
		HeadSHA:   "sha1",
		HeadRef:   "feat/malformed",
		BaseRef:   "main",
		UpdatedAt: baseTime,
	}}

	var mu sync.Mutex
	var got []review.RunRequest
	failMalformed := true

	sched := scheduler.New(scheduler.Options{
		Store: st,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curNow
		},
		AvailMemoryMB: func() (int, bool) { return 16384, true },
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return fg, nil
		},
		ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
			mu.Lock()
			got = append(got, req)
			shouldFail := failMalformed
			mu.Unlock()
			if shouldFail {
				return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha1"}, review.ErrMalformedVerdict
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
	cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

	// Tick 1 & Tick 2: two malformed_verdict failures exhaust automatic retries (Retryable: false).
	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	snap2, err := sched.Tick(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	rr := snap2.RecentResults["acme/api#55"]
	if rr.ErrorKind != "malformed_verdict" || rr.Retryable || rr.Attempts != 2 {
		t.Fatalf("after 2 failures RecentResult = %+v, want malformed_verdict with Retryable=false Attempts=2", rr)
	}

	// Tick 3: unrelated PR update (UpdatedAt advances without /re-review) must remain skipped.
	clockMu.Lock()
	curNow = baseTime.Add(time.Minute)
	clockMu.Unlock()
	fg.Mu.Lock()
	fg.PRs[0].UpdatedAt = baseTime.Add(time.Minute)
	fg.Mu.Unlock()

	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 3: %v", err)
	}
	mu.Lock()
	countAfterTick3 := len(got)
	mu.Unlock()
	if countAfterTick3 != 2 || len(fg.Reactions) != 0 {
		t.Fatalf("Tick 3 unrelated update should stay skipped (count=2, reactions=0), got count=%d reactions=%+v", countAfterTick3, fg.Reactions)
	}

	// Tick 4: trusted /re-review comment strictly after failure timestamp must trigger ReReview=true and eyes reaction.
	clockMu.Lock()
	curNow = baseTime.Add(2 * time.Minute)
	clockMu.Unlock()
	mu.Lock()
	failMalformed = false
	mu.Unlock()
	fg.Mu.Lock()
	fg.PRs[0].UpdatedAt = baseTime.Add(2 * time.Minute)
	fg.IssueCommsByPR[55] = []model.Comment{{
		ID:                501,
		Author:            "owner",
		AuthorAssociation: "OWNER",
		Body:              "/re-review",
		CreatedAt:         baseTime.Add(2 * time.Minute),
	}}
	fg.Mu.Unlock()

	if _, err := sched.Tick(context.Background(), cfg); err != nil {
		t.Fatalf("Tick 4: %v", err)
	}

	mu.Lock()
	runs := append([]review.RunRequest(nil), got...)
	mu.Unlock()
	if len(runs) != 3 || !runs[2].ReReview || runs[2].PR != 55 {
		t.Fatalf("Tick 4 expected 3rd run with ReReview=true for PR #55, got %+v", runs)
	}
	wantReaction := forgetest.RecordedReaction{IsReviewComment: false, CommentID: 501, Reaction: "eyes"}
	fg.Mu.Lock()
	reactions := append([]forgetest.RecordedReaction(nil), fg.Reactions...)
	fg.Mu.Unlock()
	if len(reactions) != 1 || reactions[0] != wantReaction {
		t.Fatalf("Tick 4 reactions = %+v, want [%+v]", reactions, wantReaction)
	}
}

func TestReReviewRetryableFailurePreservedAcross304WithoutDoubleRun(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name              string
		prNum             int
		firstErr          error
		checkCooldownTick bool
	}{
		{
			name:              "quota_exhausted_cooldown",
			prNum:             60,
			firstErr:          model.QuotaExhaustedError{RetryAfter: 5 * time.Minute, Message: "quota exceeded"},
			checkCooldownTick: true,
		},
		{
			name:              "transient_error",
			prNum:             61,
			firstErr:          errors.New("transient"),
			checkCooldownTick: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var clockMu sync.Mutex
			curNow := t0.Add(2 * time.Minute)

			rtDir := filepath.Join(t.TempDir(), "rt")
			st := secret.NewMemoryStore()
			if err := st.Set(context.Background(), "claude-oauth", []byte("oauth-retry304-tok-123456")); err != nil {
				t.Fatalf("store.Set: %v", err)
			}

			fg := newFakeForge(model.Identity{Login: "review-app[bot]", AppSlug: "review-app", IsApp: true})
			fg.ETag = fmt.Sprintf(`"e-%d"`, tc.prNum)
			fg.PRs = []model.PullRequest{{
				Number:    tc.prNum,
				Author:    "dev",
				HeadSHA:   "sha1",
				HeadRef:   "feat/retry-304",
				BaseRef:   "main",
				UpdatedAt: t0.Add(time.Minute),
			}}
			fg.ReviewsByPR[tc.prNum] = []model.Review{{
				ID:          10,
				Author:      "review-app[bot]",
				CommitID:    "sha1",
				State:       "CHANGES_REQUESTED",
				Body:        prompt.FormatReview("**Finding.** Check.", "sha1"),
				SubmittedAt: t0,
			}}
			fg.IssueCommsByPR[tc.prNum] = []model.Comment{{
				ID:                600 + int64(tc.prNum),
				Author:            "owner",
				AuthorAssociation: "OWNER",
				Body:              "/re-review",
				CreatedAt:         t0.Add(time.Minute),
			}}

			var mu sync.Mutex
			var got []review.RunRequest
			attempt := 0

			sched := scheduler.New(scheduler.Options{
				Store: st,
				Now: func() time.Time {
					clockMu.Lock()
					defer clockMu.Unlock()
					return curNow
				},
				AvailMemoryMB: func() (int, bool) { return 16384, true },
				ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
					return fg, nil
				},
				ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
					mu.Lock()
					attempt++
					n := attempt
					got = append(got, req)
					mu.Unlock()
					if n == 1 {
						return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha1"}, tc.firstErr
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
			cfg := testConfig(rtDir, model.RepoConfig{Repo: "acme/api"})

			// Tick 1: initial /re-review fails with retryable error.
			if _, err := sched.Tick(context.Background(), cfg); err != nil {
				t.Fatalf("Tick 1: %v", err)
			}
			mu.Lock()
			if len(got) != 1 || !got[0].ReReview {
				mu.Unlock()
				t.Fatalf("Tick 1 expected 1 ReReview run, got %+v", got)
			}
			mu.Unlock()

			// Switch to 304 Not Modified (no new comment, no PR update).
			fg.Mu.Lock()
			fg.NotModified = true
			fg.Mu.Unlock()

			if tc.checkCooldownTick {
				// During cooldown: must not run yet.
				clockMu.Lock()
				curNow = t0.Add(3 * time.Minute)
				clockMu.Unlock()
				if _, err := sched.Tick(context.Background(), cfg); err != nil {
					t.Fatalf("Tick during cooldown: %v", err)
				}
				mu.Lock()
				cdCount := len(got)
				mu.Unlock()
				if cdCount != 1 {
					t.Fatalf("expected 0 runs during cooldown (total=1), got %d", cdCount)
				}
				// Advance past cooldown expiry.
				clockMu.Lock()
				curNow = t0.Add(10 * time.Minute)
				clockMu.Unlock()
			}

			// Retry tick on 304: must retry /re-review with ReReview=true and succeed.
			if _, err := sched.Tick(context.Background(), cfg); err != nil {
				t.Fatalf("Retry tick (304): %v", err)
			}
			mu.Lock()
			runsAfterRetry := append([]review.RunRequest(nil), got...)
			mu.Unlock()
			if len(runsAfterRetry) != 2 || !runsAfterRetry[1].ReReview || runsAfterRetry[1].PR != tc.prNum {
				t.Fatalf("Retry tick (304) expected 2nd run with ReReview=true for PR #%d, got %+v", tc.prNum, runsAfterRetry)
			}

			// Subsequent 304 tick after success: must not double-run.
			clockMu.Lock()
			curNow = curNow.Add(time.Minute)
			clockMu.Unlock()
			if _, err := sched.Tick(context.Background(), cfg); err != nil {
				t.Fatalf("Post-success tick (304): %v", err)
			}
			mu.Lock()
			finalCount := len(got)
			mu.Unlock()
			if finalCount != 2 {
				t.Fatalf("Post-success 304 tick must not double-run (want 2), got %d", finalCount)
			}
		})
	}
}
