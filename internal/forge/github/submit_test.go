package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSubmitReviewAppAndPAT(t *testing.T) {
	ctx := context.Background()
	const headSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key, pkcs1PEM, _ := generateAppKeys(t)
	instTok := syntheticInstToken("SubApp7711")
	patTok := syntheticPAT("SubPat8822")

	type postedReview struct {
		Auth     string `json:"-"`
		CommitID string `json:"commit_id"`
		Body     string `json:"body"`
		Event    string `json:"event"`
	}
	var mu sync.Mutex
	var posted []postedReview

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			now := time.Now()
			verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": "review-bot"})
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
			now := time.Now()
			verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      instTok,
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			if r.Header.Get("Authorization") != "Bearer "+patTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/pulls/7/reviews":
			var body postedReview
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body.Auth = r.Header.Get("Authorization")
			mu.Lock()
			posted = append(posted, body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":101,"state":"SUBMITTED"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	appStore := newTestStore(t, "app-key", pkcs1PEM)
	appForge, err := github.New(model.AuthProfile{
		Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: "app-key", BaseURL: srv.URL,
	}, appStore, srv.Client())
	if err != nil {
		t.Fatalf("github.New(app): %v", err)
	}

	patStore := newTestStore(t, "gh-pat", patTok)
	patForge, err := github.New(model.AuthProfile{
		Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL,
	}, patStore, srv.Client())
	if err != nil {
		t.Fatalf("github.New(pat): %v", err)
	}
	patCommentOnly, err := github.New(model.AuthProfile{
		Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL, CommentOnly: true,
	}, patStore, srv.Client())
	if err != nil {
		t.Fatalf("github.New(pat comment_only): %v", err)
	}

	cases := []struct {
		name      string
		fg        forge.Forge
		wantAuth  string
		verdict   model.Verdict
		prAuthor  string
		wantEvent string
	}{
		{"app_clean", appForge, "Bearer " + instTok, model.Verdict{Kind: model.VerdictClean}, "bob", "APPROVE"},
		{"app_findings", appForge, "Bearer " + instTok, model.Verdict{Kind: model.VerdictFindings, Findings: 2}, "bob", "REQUEST_CHANGES"},
		{"app_skipped_low_risk", appForge, "Bearer " + instTok, model.Verdict{Kind: model.VerdictSkippedLowRisk}, "bob", "COMMENT"},
		{"app_skipped_generated", appForge, "Bearer " + instTok, model.Verdict{Kind: model.VerdictSkippedGenerated}, "bob", "COMMENT"},
		{"pat_other_author_clean", patForge, "Bearer " + patTok, model.Verdict{Kind: model.VerdictClean}, "bob", "APPROVE"},
		{"pat_other_author_findings", patForge, "Bearer " + patTok, model.Verdict{Kind: model.VerdictFindings, Findings: 1}, "bob", "REQUEST_CHANGES"},
		{"pat_other_author_skipped", patForge, "Bearer " + patTok, model.Verdict{Kind: model.VerdictSkippedLowRisk}, "bob", "COMMENT"},
		{"pat_self_pr_case_insensitive_clean", patForge, "Bearer " + patTok, model.Verdict{Kind: model.VerdictClean}, "ALICE", "COMMENT"},
		{"pat_self_pr_findings_fallback", patForge, "Bearer " + patTok, model.Verdict{Kind: model.VerdictFindings, Findings: 3}, "Alice", "COMMENT"},
		{"pat_comment_only_clean", patCommentOnly, "Bearer " + patTok, model.Verdict{Kind: model.VerdictClean}, "bob", "COMMENT"},
		{"pat_comment_only_findings", patCommentOnly, "Bearer " + patTok, model.Verdict{Kind: model.VerdictFindings, Findings: 1}, "bob", "COMMENT"},
		{"app_findings_non_blocking", appForge, "Bearer " + instTok, model.Verdict{Kind: model.VerdictFindings, Findings: 1, NonBlocking: true}, "bob", "COMMENT"},
		{"app_findings_blocking", appForge, "Bearer " + instTok, model.Verdict{Kind: model.VerdictFindings, Findings: 2, NonBlocking: false}, "bob", "REQUEST_CHANGES"},
		{"pat_other_author_findings_non_blocking", patForge, "Bearer " + patTok, model.Verdict{Kind: model.VerdictFindings, Findings: 2, NonBlocking: true}, "bob", "COMMENT"},
		{"pat_other_author_findings_blocking", patForge, "Bearer " + patTok, model.Verdict{Kind: model.VerdictFindings, Findings: 2, NonBlocking: false}, "bob", "REQUEST_CHANGES"},
		{"pat_comment_only_findings_non_blocking", patCommentOnly, "Bearer " + patTok, model.Verdict{Kind: model.VerdictFindings, Findings: 1, NonBlocking: true}, "bob", "COMMENT"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.fg.SubmitReview(ctx, "acme/api", 7, forge.SubmitReviewRequest{
				CommitID: headSHA,
				Body:     "review body for " + tc.name,
				Verdict:  tc.verdict,
				PRAuthor: tc.prAuthor,
			})
			if err != nil {
				t.Fatalf("SubmitReview: %v", err)
			}
			if res.EventPosted != tc.wantEvent || res.HTTPStatus != http.StatusOK {
				t.Fatalf("SubmitReviewResult = %+v, want EventPosted=%q HTTPStatus=200", res, tc.wantEvent)
			}
			mu.Lock()
			got := posted[len(posted)-1]
			mu.Unlock()
			if got.Auth != tc.wantAuth || got.CommitID != headSHA || got.Event != tc.wantEvent || !strings.Contains(got.Body, tc.name) {
				t.Fatalf("posted review = %+v, want event=%q sha=%q", got, tc.wantEvent, headSHA)
			}
		})
	}

	for _, bad := range []struct {
		repo string
		pr   int
	}{
		{"acme/api?x=1", 7},
		{"acme/api#frag", 7},
		{"acme/api", 0},
	} {
		if _, err := patForge.SubmitReview(ctx, bad.repo, bad.pr, forge.SubmitReviewRequest{
			CommitID: headSHA, Body: "b", Verdict: model.Verdict{Kind: model.VerdictClean},
		}); err == nil {
			t.Fatalf("SubmitReview(%q, %d) expected validation error", bad.repo, bad.pr)
		}
	}
}

func TestPublishCheckRunAppAndPAT(t *testing.T) {
	ctx := context.Background()
	const headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	key, pkcs1PEM, _ := generateAppKeys(t)
	instTok := syntheticInstToken("ChkApp9933")
	patTok := syntheticPAT("ChkPat4455")

	type checkRunWire struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		Output     struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		} `json:"output"`
	}

	var checkStatus atomic.Int32
	checkStatus.Store(http.StatusCreated)
	var httpHits atomic.Int32
	var mu sync.Mutex
	var gotChecks []checkRunWire

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			now := time.Now()
			verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": "check-app"})
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
			now := time.Now()
			verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      instTok,
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/check-runs":
			if r.Header.Get("Authorization") != "Bearer "+instTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			st := int(checkStatus.Load())
			if st != http.StatusCreated {
				w.WriteHeader(st)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "check boom " + instTok + " " + pkcs1PEM})
				return
			}
			var cw checkRunWire
			if err := json.NewDecoder(r.Body).Decode(&cw); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			gotChecks = append(gotChecks, cw)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":501,"status":"completed"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	patStore := newTestStore(t, "gh-pat", patTok)
	patForge, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, patStore, srv.Client())
	if err != nil {
		t.Fatalf("github.New(pat): %v", err)
	}
	before := httpHits.Load()
	if err := patForge.PublishCheckRun(ctx, "acme/api", forge.CheckRunRequest{
		HeadSHA: headSHA, Name: "auto-review", Status: "completed", Conclusion: "success", Title: "Clean", Summary: "ok",
	}); err == nil {
		t.Fatal("expected PublishCheckRun to reject github-pat")
	}
	if httpHits.Load() != before {
		t.Fatalf("github-pat PublishCheckRun hit HTTP server %d times", httpHits.Load()-before)
	}

	appStore := newTestStore(t, "app-key", pkcs1PEM)
	appForge, err := github.New(model.AuthProfile{
		Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: "app-key", BaseURL: srv.URL,
	}, appStore, srv.Client())
	if err != nil {
		t.Fatalf("github.New(app): %v", err)
	}

	for _, conclusion := range []string{"success", "failure", "neutral"} {
		err := appForge.PublishCheckRun(ctx, "acme/api", forge.CheckRunRequest{
			HeadSHA:    headSHA,
			Name:       "auto-review",
			Status:     "completed",
			Conclusion: conclusion,
			Title:      "Verdict " + conclusion,
			Summary:    "Summary for " + conclusion,
		})
		if err != nil {
			t.Fatalf("PublishCheckRun(%s): %v", conclusion, err)
		}
		mu.Lock()
		got := gotChecks[len(gotChecks)-1]
		mu.Unlock()
		if got.Name != "auto-review" || got.HeadSHA != headSHA || got.Status != "completed" ||
			got.Conclusion != conclusion || got.Output.Title != "Verdict "+conclusion || got.Output.Summary != "Summary for "+conclusion {
			t.Fatalf("posted check run mismatch: %+v", got)
		}
	}

	if err := appForge.PublishCheckRun(ctx, "acme/api?bad=1", forge.CheckRunRequest{
		HeadSHA: headSHA, Name: "auto-review", Status: "completed", Conclusion: "success",
	}); err == nil {
		t.Fatal("expected invalid repo slug error")
	}

	checkStatus.Store(http.StatusInternalServerError)
	err = appForge.PublishCheckRun(ctx, "acme/api", forge.CheckRunRequest{
		HeadSHA: headSHA, Name: "auto-review", Status: "completed", Conclusion: "success",
	})
	assertAppErrorScrubbed(t, err, instTok, pkcs1PEM)
}

func TestSubmitReviewErrorClassificationAndScrubbing(t *testing.T) {
	ctx := context.Background()
	const (
		currSHA = "cccccccccccccccccccccccccccccccccccccccc"
		newSHA  = "dddddddddddddddddddddddddddddddddddddddd"
	)
	patTok := syntheticPAT("ErrCls5566")

	type mode struct {
		status       int
		headers      map[string]string
		body         string
		upstreamHead string
	}
	var cur mode
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+patTok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		m := cur
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls/7":
			_, _ = w.Write([]byte(`{"number":7,"title":"T","user":{"login":"bob"},"head":{"sha":"` + m.upstreamHead + `","ref":"f"},"base":{"ref":"v2"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/pulls/7/reviews":
			for k, v := range m.headers {
				w.Header().Set(k, v)
			}
			w.WriteHeader(m.status)
			_, _ = w.Write([]byte(m.body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := newTestStore(t, "gh-pat", patTok)
	fg, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	cases := []struct {
		name            string
		mode            mode
		wantKind        string
		wantStatus      int
		wantRetryable   bool
		wantRateLimited bool
	}{
		{
			name:          "422_stale_head",
			mode:          mode{status: 422, body: `{"message":"Pull request review thread invalid ` + patTok + `"}`, upstreamHead: newSHA},
			wantKind:      "stale_head",
			wantStatus:    422,
			wantRetryable: false,
		},
		{
			name:          "422_current_sha_rejected",
			mode:          mode{status: 422, body: `{"message":"Unprocessable Entity ` + patTok + `"}`, upstreamHead: currSHA},
			wantKind:      "github_rejected",
			wantStatus:    422,
			wantRetryable: false,
		},
		{
			name:            "429_rate_limited",
			mode:            mode{status: 429, headers: map[string]string{"Retry-After": "30"}, body: `{"message":"rate limit ` + patTok + `"}`},
			wantKind:        "github_transient",
			wantStatus:      429,
			wantRetryable:   true,
			wantRateLimited: true,
		},
		{
			name:            "403_secondary_rate_limit",
			mode:            mode{status: 403, headers: map[string]string{"Retry-After": "60"}, body: `{"message":"You have exceeded a secondary rate limit. ` + patTok + `"}`},
			wantKind:        "github_transient",
			wantStatus:      403,
			wantRetryable:   true,
			wantRateLimited: true,
		},
		{
			name:          "502_server_error",
			mode:          mode{status: 502, body: `{"message":"Bad Gateway ` + patTok + `"}`},
			wantKind:      "github_transient",
			wantStatus:    502,
			wantRetryable: true,
		},
	}

	req := forge.SubmitReviewRequest{CommitID: currSHA, Body: "ok", Verdict: model.Verdict{Kind: model.VerdictClean}, PRAuthor: "bob"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			cur = tc.mode
			mu.Unlock()
			_, err := fg.SubmitReview(ctx, "acme/api", 7, req)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			assertAppErrorScrubbed(t, err, patTok)
			var se *forge.SubmitError
			if !errors.As(err, &se) {
				t.Fatalf("expected *forge.SubmitError, got %T (%v)", err, err)
			}
			if se.Kind != tc.wantKind || se.HTTPStatus != tc.wantStatus || se.Retryable != tc.wantRetryable {
				t.Fatalf("SubmitError = %+v, want kind=%q status=%d retryable=%v", se, tc.wantKind, tc.wantStatus, tc.wantRetryable)
			}
			if tc.wantRateLimited && !errors.Is(err, model.ErrRateLimited) {
				t.Fatalf("expected ErrRateLimited in error chain, got %v", err)
			}
		})
	}

	t.Run("transport_error_is_transient_and_scrubbed", func(t *testing.T) {
		badClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/user" {
					return srv.Client().Transport.RoundTrip(r)
				}
				return nil, errors.New("dial tcp failed with Bearer " + patTok)
			}),
		}
		tf, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, badClient)
		if err != nil {
			t.Fatalf("github.New(transport): %v", err)
		}
		_, err = tf.SubmitReview(ctx, "acme/api", 7, req)
		assertAppErrorScrubbed(t, err, patTok)
		var se *forge.SubmitError
		if !errors.As(err, &se) {
			t.Fatalf("expected *forge.SubmitError, got %T (%v)", err, err)
		}
		if se.Kind != "github_transient" || se.HTTPStatus != 0 || !se.Retryable {
			t.Fatalf("transport SubmitError = %+v, want kind=github_transient status=0 retryable=true", se)
		}
	})
}
