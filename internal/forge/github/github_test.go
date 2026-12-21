package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func syntheticPAT(seed string) string {
	return "gh" + "p_" + strings.Repeat(seed, 4)
}

func newTestStore(t *testing.T, name, val string) *secret.MemoryStore {
	t.Helper()
	st := secret.NewMemoryStore()
	if val != "" {
		if err := st.Set(context.Background(), name, []byte(val)); err != nil {
			t.Fatalf("store.Set(%s): %v", name, err)
		}
	}
	return st
}

func TestNewValidation(t *testing.T) {
	st := newTestStore(t, "gh-pat", syntheticPAT("A1b2C3d4E5"))

	cases := []struct {
		name    string
		profile model.AuthProfile
		store   secret.Store
	}{
		{
			name:    "nil-store",
			profile: model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat"},
			store:   nil,
		},
		{
			name:    "unsupported-kind",
			profile: model.AuthProfile{Kind: "linear", TokenSecret: "gh-pat"},
			store:   st,
		},
		{
			name:    "missing-token-secret-name",
			profile: model.AuthProfile{Kind: "github-pat"},
			store:   st,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := github.New(tc.profile, tc.store, nil); err == nil {
				t.Fatalf("github.New(%s) expected error, got nil", tc.name)
			}
		})
	}
}

func TestWhoAmICachingRotationAndGitToken(t *testing.T) {
	ctx := context.Background()
	tok1 := syntheticPAT("A1b2C3d4E5")
	tok2 := syntheticPAT("Z9y8X7w6V5")

	var userCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		userCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer " + tok1:
			_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
		case "Bearer " + tok2:
			_, _ = w.Write([]byte(`{"login":"bob","type":"User"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"bad credentials"}`))
		}
	}))
	defer srv.Close()

	st := newTestStore(t, "gh-pat", tok1)
	f, err := github.New(model.AuthProfile{
		Kind:        "github-pat",
		TokenSecret: "gh-pat",
		BaseURL:     srv.URL,
	}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	var _ forge.Forge = f
	if !strings.HasPrefix(f.Name(), "github") {
		t.Fatalf("Name() = %q, want github prefix", f.Name())
	}

	gotTok, err := f.GitToken(ctx)
	if err != nil || gotTok != tok1 {
		t.Fatalf("GitToken() = (%q, %v), want (%q, nil)", gotTok, err, tok1)
	}

	id1, err := f.WhoAmI(ctx)
	if err != nil {
		t.Fatalf("first WhoAmI failed: %v", err)
	}
	if id1.Login != "alice" || id1.IsApp {
		t.Fatalf("unexpected identity 1: %+v", id1)
	}
	if userCalls.Load() != 1 {
		t.Fatalf("expected 1 GET /user call, got %d", userCalls.Load())
	}

	// Second call with same token hits in-RAM HMAC cache.
	id2, err := f.WhoAmI(ctx)
	if err != nil || id2 != id1 {
		t.Fatalf("cached WhoAmI = (%+v, %v), want %+v", id2, err, id1)
	}
	if userCalls.Load() != 1 {
		t.Fatalf("expected cached WhoAmI not to call GET /user, got %d", userCalls.Load())
	}

	// Secret rotation must invalidate cached identity and update GitToken.
	if err := st.Set(ctx, "gh-pat", []byte(tok2)); err != nil {
		t.Fatalf("rotate secret: %v", err)
	}
	gotTok2, err := f.GitToken(ctx)
	if err != nil || gotTok2 != tok2 {
		t.Fatalf("rotated GitToken() = (%q, %v), want rotated token", gotTok2, err)
	}

	id3, err := f.WhoAmI(ctx)
	if err != nil {
		t.Fatalf("rotated WhoAmI failed: %v", err)
	}
	if id3.Login != "bob" || id3.IsApp {
		t.Fatalf("unexpected rotated identity: %+v", id3)
	}
	if userCalls.Load() != 2 {
		t.Fatalf("expected 2 GET /user calls after rotation, got %d", userCalls.Load())
	}

	id4, err := f.WhoAmI(ctx)
	if err != nil || id4 != id3 || userCalls.Load() != 2 {
		t.Fatalf("expected cached rotated identity (calls=%d): %+v err=%v", userCalls.Load(), id4, err)
	}

	// Unauthorized response must fail without leaking token.
	badTok := syntheticPAT("BadTok9876")
	if err := st.Set(ctx, "gh-pat", []byte(badTok)); err != nil {
		t.Fatalf("set bad token: %v", err)
	}
	if _, err := f.WhoAmI(ctx); err == nil {
		t.Fatal("expected error on HTTP 401")
	} else if strings.Contains(err.Error(), badTok) {
		t.Fatal("WhoAmI error leaked token")
	}

	// Missing secret returns ErrSecretNotFound.
	emptyStore := secret.NewMemoryStore()
	fMissing, err := github.New(model.AuthProfile{
		Kind:        "github-pat",
		TokenSecret: "gh-pat",
		BaseURL:     srv.URL,
	}, emptyStore, srv.Client())
	if err != nil {
		t.Fatalf("github.New emptyStore: %v", err)
	}
	if _, err := fMissing.GitToken(ctx); !errors.Is(err, model.ErrSecretNotFound) {
		t.Fatalf("GitToken missing secret err = %v, want ErrSecretNotFound", err)
	}
	if _, err := fMissing.WhoAmI(ctx); !errors.Is(err, model.ErrSecretNotFound) {
		t.Fatalf("WhoAmI missing secret err = %v, want ErrSecretNotFound", err)
	}
}

func TestGetPR(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("PrRead1234")
	updatedAt := "2026-03-01T12:34:56Z"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/api/pulls/7":
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"number": 7,
				"title": "Add forge adapter",
				"body": "Closes #14",
				"draft": true,
				"updated_at": %q,
				"user": {"login": "dev-author", "type": "User"},
				"head": {"sha": "abc123def456", "ref": "feat/forge"},
				"base": {"ref": "v2"},
				"labels": [{"name": "go"}, {"name": "priority"}],
				"assignees": [{"login": "alice"}, {"login": "bob"}]
			}`, updatedAt)))
		case "/repos/acme/api/pulls/8":
			_, _ = w.Write([]byte(`{
				"number": 8,
				"title": "Bot bump",
				"body": "",
				"draft": false,
				"updated_at": "2026-03-02T00:00:00Z",
				"user": {"login": "dep-bot[bot]", "type": "Bot"},
				"head": {"sha": "def789", "ref": "deps/mod"},
				"base": {"ref": "main"},
				"labels": [],
				"assignees": []
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	defer srv.Close()

	st := newTestStore(t, "gh-pat", tok)
	f, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	pr, err := f.GetPR(ctx, "acme/api", 7)
	if err != nil {
		t.Fatalf("GetPR(7): %v", err)
	}
	wantTime, _ := time.Parse(time.RFC3339, updatedAt)
	if pr.Number != 7 ||
		pr.Title != "Add forge adapter" ||
		pr.Body != "Closes #14" ||
		pr.Author != "dev-author" ||
		pr.AuthorIsBot ||
		!pr.IsDraft ||
		pr.HeadSHA != "abc123def456" ||
		pr.HeadRef != "feat/forge" ||
		pr.BaseRef != "v2" ||
		!pr.UpdatedAt.Equal(wantTime) ||
		!slices.Equal(pr.Labels, []string{"go", "priority"}) ||
		!slices.Equal(pr.Assignees, []string{"alice", "bob"}) {
		t.Fatalf("unexpected GetPR(7) result: %+v", pr)
	}

	botPR, err := f.GetPR(ctx, "acme/api", 8)
	if err != nil {
		t.Fatalf("GetPR(8): %v", err)
	}
	if !botPR.AuthorIsBot || botPR.IsDraft || botPR.Author != "dep-bot[bot]" {
		t.Fatalf("unexpected bot PR fields: %+v", botPR)
	}

	if _, err := f.GetPR(ctx, "acme/api", 99); err == nil {
		t.Fatal("expected error for 404 PR")
	}
}

func TestGetCIStatus(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("CiCheck123")
	const sha = "0123456789abcdef0123456789abcdef01234567"

	type endpointResp struct {
		status int
		body   string
	}
	cases := []struct {
		name           string
		runs           endpointResp
		checks         endpointResp
		commitStatus   endpointResp
		wantState      model.CIState
		wantUnreadable int
		minItems       int
	}{
		{
			name:         "settled-all-green",
			runs:         endpointResp{200, `{"workflow_runs":[{"name":"CI","status":"completed","conclusion":"success"}]}`},
			checks:       endpointResp{200, `{"check_runs":[{"name":"lint","status":"completed","conclusion":"neutral"}]}`},
			commitStatus: endpointResp{200, `{"state":"success","statuses":[{"context":"legacy/ci","state":"success"}]}`},
			wantState:    model.CISettled,
			minItems:     3,
		},
		{
			name:         "settled-no-checks",
			runs:         endpointResp{200, `{"workflow_runs":[]}`},
			checks:       endpointResp{200, `{"check_runs":[]}`},
			commitStatus: endpointResp{200, `{"state":"success","statuses":[]}`},
			wantState:    model.CISettled,
		},
		{
			name:         "pending-workflow-run",
			runs:         endpointResp{200, `{"workflow_runs":[{"name":"CI","status":"in_progress","conclusion":""}]}`},
			checks:       endpointResp{200, `{"check_runs":[{"name":"lint","status":"completed","conclusion":"success"}]}`},
			commitStatus: endpointResp{200, `{"state":"success","statuses":[{"context":"legacy/ci","state":"success"}]}`},
			wantState:    model.CIPending,
		},
		{
			name:         "pending-check-run",
			runs:         endpointResp{200, `{"workflow_runs":[{"name":"CI","status":"completed","conclusion":"success"}]}`},
			checks:       endpointResp{200, `{"check_runs":[{"name":"unit","status":"queued","conclusion":""}]}`},
			commitStatus: endpointResp{200, `{"state":"success","statuses":[]}`},
			wantState:    model.CIPending,
		},
		{
			name:         "pending-commit-status",
			runs:         endpointResp{200, `{"workflow_runs":[{"name":"CI","status":"completed","conclusion":"success"}]}`},
			checks:       endpointResp{200, `{"check_runs":[]}`},
			commitStatus: endpointResp{200, `{"state":"pending","statuses":[{"context":"external/build","state":"pending"}]}`},
			wantState:    model.CIPending,
		},
		{
			name:         "pending-overrides-failed",
			runs:         endpointResp{200, `{"workflow_runs":[{"name":"CI","status":"completed","conclusion":"failure"}]}`},
			checks:       endpointResp{200, `{"check_runs":[{"name":"slow","status":"in_progress","conclusion":""}]}`},
			commitStatus: endpointResp{200, `{"state":"success","statuses":[]}`},
			wantState:    model.CIPending,
		},
		{
			name:         "failed-workflow-timed-out",
			runs:         endpointResp{200, `{"workflow_runs":[{"name":"CI","status":"completed","conclusion":"timed_out"}]}`},
			checks:       endpointResp{200, `{"check_runs":[{"name":"lint","status":"completed","conclusion":"success"}]}`},
			commitStatus: endpointResp{200, `{"state":"success","statuses":[]}`},
			wantState:    model.CIFailed,
		},
		{
			name:         "failed-check-run-action-required",
			runs:         endpointResp{200, `{"workflow_runs":[{"name":"CI","status":"completed","conclusion":"success"}]}`},
			checks:       endpointResp{200, `{"check_runs":[{"name":"sec","status":"completed","conclusion":"action_required"}]}`},
			commitStatus: endpointResp{200, `{"state":"success","statuses":[]}`},
			wantState:    model.CIFailed,
		},
		{
			name:         "failed-commit-status-error",
			runs:         endpointResp{200, `{"workflow_runs":[]}`},
			checks:       endpointResp{200, `{"check_runs":[]}`},
			commitStatus: endpointResp{200, `{"state":"error","statuses":[{"context":"deploy","state":"error"}]}`},
			wantState:    model.CIFailed,
		},
		{
			name:           "partial-403-settled",
			runs:           endpointResp{403, `{"message":"forbidden"}`},
			checks:         endpointResp{200, `{"check_runs":[{"name":"lint","status":"completed","conclusion":"success"}]}`},
			commitStatus:   endpointResp{200, `{"state":"success","statuses":[]}`},
			wantState:      model.CISettled,
			wantUnreadable: 1,
		},
		{
			name:           "partial-403-failed",
			runs:           endpointResp{403, `{"message":"forbidden"}`},
			checks:         endpointResp{200, `{"check_runs":[{"name":"lint","status":"completed","conclusion":"failure"}]}`},
			commitStatus:   endpointResp{200, `{"state":"success","statuses":[]}`},
			wantState:      model.CIFailed,
			wantUnreadable: 1,
		},
		{
			name:           "all-403-unknown",
			runs:           endpointResp{403, `{"message":"forbidden"}`},
			checks:         endpointResp{403, `{"message":"forbidden"}`},
			commitStatus:   endpointResp{403, `{"message":"forbidden"}`},
			wantState:      model.CIUnknown,
			wantUnreadable: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+tok {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/repos/acme/api/actions/runs":
					if r.URL.Query().Get("head_sha") != sha {
						t.Errorf("actions/runs missing head_sha=%s, got %q", sha, r.URL.RawQuery)
					}
					w.WriteHeader(tc.runs.status)
					_, _ = w.Write([]byte(tc.runs.body))
				case "/repos/acme/api/commits/" + sha + "/check-runs":
					w.WriteHeader(tc.checks.status)
					_, _ = w.Write([]byte(tc.checks.body))
				case "/repos/acme/api/commits/" + sha + "/status":
					w.WriteHeader(tc.commitStatus.status)
					_, _ = w.Write([]byte(tc.commitStatus.body))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			st := newTestStore(t, "gh-pat", tok)
			f, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
			if err != nil {
				t.Fatalf("github.New: %v", err)
			}

			got, err := f.GetCIStatus(ctx, "acme/api", sha)
			if err != nil {
				t.Fatalf("GetCIStatus: %v", err)
			}
			if got.State != tc.wantState {
				t.Fatalf("CIStatus.State = %q, want %q (unreadable=%v items=%+v)", got.State, tc.wantState, got.Unreadable, got.Items)
			}
			if len(got.Unreadable) != tc.wantUnreadable {
				t.Fatalf("len(Unreadable) = %d (%v), want %d", len(got.Unreadable), got.Unreadable, tc.wantUnreadable)
			}
			if len(got.Items) < tc.minItems {
				t.Fatalf("len(Items) = %d, want >= %d", len(got.Items), tc.minItems)
			}
		})
	}
}

func TestListReviewsPagination(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("RevPage123")
	t1 := "2026-03-01T10:00:00Z"
	t2 := "2026-03-01T11:00:00Z"
	t3 := "2026-03-01T12:00:00Z"

	var pageCalls atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/repos/acme/api/pulls/7/reviews" {
			http.NotFound(w, r)
			return
		}
		pageCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("page")
		if page == "" || page == "1" {
			if r.URL.Query().Get("per_page") != "100" {
				t.Errorf("expected per_page=100 on page 1, got %q", r.URL.RawQuery)
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/api/pulls/7/reviews?page=2&per_page=100>; rel="next", <%s/repos/acme/api/pulls/7/reviews?page=2&per_page=100>; rel="last"`, srvURL, srvURL))
			_, _ = w.Write([]byte(fmt.Sprintf(`[
				{"id":11,"user":{"login":"alice"},"commit_id":"sha1","state":"COMMENTED","body":"first","submitted_at":%q},
				{"id":12,"user":{"login":"bob"},"commit_id":"sha1","state":"DISMISSED","body":"old","submitted_at":%q}
			]`, t1, t2)))
			return
		}
		if page == "2" {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/api/pulls/7/reviews?page=1&per_page=100>; rel="prev"`, srvURL))
			_, _ = w.Write([]byte(fmt.Sprintf(`[
				{"id":13,"user":{"login":"alice"},"commit_id":"sha2","state":"APPROVED","body":"lgtm","submitted_at":%q}
			]`, t3)))
			return
		}
		t.Errorf("unexpected page query: %q", r.URL.RawQuery)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	srvURL = srv.URL

	st := newTestStore(t, "gh-pat", tok)
	f, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	reviews, err := f.ListReviews(ctx, "acme/api", 7)
	if err != nil {
		t.Fatalf("ListReviews: %v", err)
	}
	if pageCalls.Load() != 2 {
		t.Fatalf("expected 2 paginated requests, got %d", pageCalls.Load())
	}
	if len(reviews) != 3 {
		t.Fatalf("len(reviews) = %d, want 3 (%+v)", len(reviews), reviews)
	}
	wantT3, _ := time.Parse(time.RFC3339, t3)
	if reviews[0].ID != 11 || reviews[0].Author != "alice" ||
		reviews[1].ID != 12 || reviews[1].State != "DISMISSED" ||
		reviews[2].ID != 13 || reviews[2].CommitID != "sha2" || reviews[2].State != "APPROVED" || reviews[2].Body != "lgtm" || !reviews[2].SubmittedAt.Equal(wantT3) {
		t.Fatalf("unexpected paginated reviews: %+v", reviews)
	}
}

func TestHealth(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("Health1234")

	var userStatus, repoStatus int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			w.WriteHeader(userStatus)
			if userStatus == http.StatusOK {
				_ = json.NewEncoder(w).Encode(map[string]string{"login": "alice"})
			}
		case "/repos/acme/api":
			w.WriteHeader(repoStatus)
			if repoStatus == http.StatusOK {
				_ = json.NewEncoder(w).Encode(map[string]string{"full_name": "acme/api"})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := newTestStore(t, "gh-pat", tok)
	f, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	userStatus, repoStatus = http.StatusOK, http.StatusOK
	if err := f.Health(ctx, "acme/api"); err != nil {
		t.Fatalf("Health(acme/api) unexpected error: %v", err)
	}
	if err := f.Health(ctx, ""); err != nil {
		t.Fatalf("Health(\"\") unexpected error: %v", err)
	}

	userStatus, repoStatus = http.StatusOK, http.StatusNotFound
	if err := f.Health(ctx, "acme/api"); err == nil {
		t.Fatal("Health expected error when repo returns 404")
	}

	userStatus, repoStatus = http.StatusUnauthorized, http.StatusOK
	if err := f.Health(ctx, ""); err == nil {
		t.Fatal("Health expected error when /user returns 401")
	} else if strings.Contains(err.Error(), tok) {
		t.Fatal("Health error leaked token")
	}
}

func TestRejectQueryAndFragmentInRepoSlug(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("SlugInj99Z")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	st := newTestStore(t, "gh-pat", tok)
	f, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	for _, badRepo := range []string{"acme/api?state=open", "acme/api#frag", "acme/../evil"} {
		t.Run(badRepo, func(t *testing.T) {
			before := hits.Load()
			if _, err := f.GetPR(ctx, badRepo, 7); err == nil {
				t.Fatalf("GetPR(%q) expected validation error, got nil", badRepo)
			}
			if _, err := f.ListOpenPRs(ctx, badRepo, forge.ListOptions{}, ""); err == nil {
				t.Fatalf("ListOpenPRs(%q) expected validation error, got nil", badRepo)
			}
			if _, err := f.ListReviews(ctx, badRepo, 7); err == nil {
				t.Fatalf("ListReviews(%q) expected validation error, got nil", badRepo)
			}
			if got := hits.Load(); got != before {
				t.Fatalf("forge(%q) hit HTTP server %d time(s) before validation failed", badRepo, got-before)
			}

			before = hits.Load()
			if err := f.Health(ctx, badRepo); err == nil {
				t.Fatalf("Health(%q) expected validation error, got nil", badRepo)
			}
			if got := hits.Load(); got != before {
				t.Fatalf("Health(%q) hit HTTP server %d time(s) before validation failed", badRepo, got-before)
			}
		})
	}
}

func TestGitHubPATContractExpectations(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("PatCtr1234")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	st := newTestStore(t, "gh-pat", tok)
	fg, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	if fg.Name() != "github-pat" {
		t.Fatalf("Name() = %q, want github-pat", fg.Name())
	}
	before := hits.Load()
	if ok, err := fg.OnlyBaseMergesSince(ctx, "acme/api", "v2", "same111", "same111"); err != nil || ok || hits.Load() != before {
		t.Fatalf("OnlyBaseMergesSince(same SHA) = (%v, %v) hits=%d, want (false, nil, 0)", ok, err, hits.Load()-before)
	}
	if err := fg.PublishCheckRun(ctx, "acme/api", forge.CheckRunRequest{HeadSHA: "sha1", Name: "auto-review"}); err == nil {
		t.Fatal("github-pat PublishCheckRun expected error")
	}
}

func TestGetCommitTreeAndCompareDiff(t *testing.T) {
	ctx := context.Background()
	const (
		commitSHA = "0123456789abcdef0123456789abcdef01234567"
		treeSHA   = "fedcba9876543210fedcba9876543210fedcba98"
		sampleDif = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n"
	)

	newClients := func(t *testing.T, baseURL string, httpClient *http.Client, patTok string) []struct {
		name string
		fg   forge.Forge
	} {
		t.Helper()
		_, pkcs1, _ := generateAppKeys(t)
		stPAT := newTestStore(t, "gh-pat", patTok)
		patFG, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: baseURL}, stPAT, httpClient)
		if err != nil {
			t.Fatalf("github.New(pat): %v", err)
		}
		stApp := newTestStore(t, "gh-app-key", pkcs1)
		appFG, err := github.New(model.AuthProfile{
			Kind:             "github-app",
			AppID:            42,
			InstallationID:   99,
			PrivateKeySecret: "gh-app-key",
			BaseURL:          baseURL,
		}, stApp, httpClient)
		if err != nil {
			t.Fatalf("github.New(app): %v", err)
		}
		return []struct {
			name string
			fg   forge.Forge
		}{
			{name: "patClient", fg: patFG},
			{name: "appClient", fg: appFG},
		}
	}

	t.Run("success_both_pat_and_app", func(t *testing.T) {
		patTok := syntheticPAT("TreeDiff12")
		instTok := syntheticInstToken("TreeDiffApp")
		var gotAccept atomic.Value

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/app/installations/99/access_tokens" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      instTok,
					"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				})
				return
			}
			auth := r.Header.Get("Authorization")
			if auth != "Bearer "+patTok && auth != "Bearer "+instTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/repos/acme/api/git/commits/" + commitSHA:
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"sha":%q,"tree":{"sha":%q}}`, commitSHA, treeSHA)
			case "/repos/acme/api/compare/main..." + commitSHA:
				gotAccept.Store(r.Header.Get("Accept"))
				if r.Header.Get("Accept") != "application/vnd.github.v3.diff" {
					w.WriteHeader(http.StatusNotAcceptable)
					return
				}
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte(sampleDif))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		for _, cl := range newClients(t, srv.URL, srv.Client(), patTok) {
			t.Run(cl.name, func(t *testing.T) {
				gotTree, err := cl.fg.GetCommitTree(ctx, "acme/api", commitSHA)
				if err != nil {
					t.Fatalf("GetCommitTree: %v", err)
				}
				if gotTree != treeSHA {
					t.Fatalf("GetCommitTree = %q, want %q", gotTree, treeSHA)
				}

				gotDiff, err := cl.fg.CompareDiff(ctx, "acme/api", "main", commitSHA)
				if err != nil {
					t.Fatalf("CompareDiff: %v", err)
				}
				if gotDiff != sampleDif {
					t.Fatalf("CompareDiff = %q, want %q", gotDiff, sampleDif)
				}
				if acc, _ := gotAccept.Load().(string); acc != "application/vnd.github.v3.diff" {
					t.Fatalf("CompareDiff Accept header = %q, want application/vnd.github.v3.diff", acc)
				}
			})
		}
	})

	t.Run("compare_diff_errors_406_422_and_truncation", func(t *testing.T) {
		patTok := syntheticPAT("DiffErr99Z")
		var mode atomic.Value
		mode.Store("406")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+patTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch mode.Load().(string) {
			case "406":
				w.WriteHeader(http.StatusNotAcceptable)
				_, _ = w.Write([]byte(`{"message":"diff too large"}`))
			case "422":
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"too many files"}`))
			case "truncated":
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
				chunk := strings.Repeat("a", 64*1024)
				for written := 0; written < (4<<20)+1024; written += len(chunk) {
					_, _ = w.Write([]byte(chunk))
				}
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

		for _, tc := range []string{"406", "422", "truncated"} {
			t.Run(tc, func(t *testing.T) {
				mode.Store(tc)
				if _, err := fg.CompareDiff(ctx, "acme/api", "main", commitSHA); err == nil {
					t.Fatalf("CompareDiff(%s) expected error, got nil", tc)
				}
			})
		}
	})

	t.Run("validation_errors_no_http", func(t *testing.T) {
		patTok := syntheticPAT("ValSlug123")
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.NotFound(w, r)
		}))
		defer srv.Close()

		st := newTestStore(t, "gh-pat", patTok)
		fg, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
		if err != nil {
			t.Fatalf("github.New: %v", err)
		}

		if _, err := fg.GetCommitTree(ctx, "acme/api?bad=1", commitSHA); err == nil {
			t.Fatal("GetCommitTree expected error for invalid repo slug")
		}
		if _, err := fg.CompareDiff(ctx, "acme/api#frag", "main", commitSHA); err == nil {
			t.Fatal("CompareDiff expected error for invalid repo slug")
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP hits on invalid repo slug, got %d", hits.Load())
		}
	})
}

func TestGitHubPATContract(t *testing.T) {
	tok1, tok2 := syntheticPAT("a"), syntheticPAT("b")
	var st *secret.MemoryStore
	forgetest.RunContract(t, forgetest.ContractConfig{
		Name:                          "github-pat",
		SupportsCheckRun:              false,
		SupportsSelfPRCommentFallback: true,
		ExpectedLogin:                 "alice",
		ExpectedGitToken:              tok1,
		SecretValues:                  []string{tok1, tok2},
		NewAdapter: func(t *testing.T, srv *forgetest.FixtureServer) forge.Forge {
			st = newTestStore(t, "gh-pat", tok1)
			fg, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
			if err != nil {
				t.Fatalf("github.New: %v", err)
			}
			return fg
		},
		RotateSecret: func(t *testing.T, srv *forgetest.FixtureServer) (string, string) {
			if err := st.Set(context.Background(), "gh-pat", []byte(tok2)); err != nil {
				t.Fatalf("store.Set: %v", err)
			}
			srv.SetAuth("bob", "", tok2)
			return "bob", tok2
		},
	})
}
