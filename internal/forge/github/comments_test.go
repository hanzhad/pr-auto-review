package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func TestListCommentsPaginationAndMapping(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("CmtPage123")
	t1 := "2026-03-01T10:00:00Z"
	t2 := "2026-03-01T11:00:00Z"
	t3 := "2026-03-01T12:00:00Z"

	var reviewCalls, issueCalls atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("page")
		switch r.URL.Path {
		case "/repos/acme/api/pulls/7/comments":
			reviewCalls.Add(1)
			if page == "" || page == "1" {
				if r.URL.Query().Get("per_page") != "100" {
					t.Errorf("review comments missing per_page=100: %q", r.URL.RawQuery)
				}
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/api/pulls/7/comments?page=2&per_page=100>; rel="next"`, srvURL))
				_, _ = w.Write([]byte(fmt.Sprintf(`[
					{"id":21,"user":{"login":"alice"},"path":"src/a.go","body":"check nil","created_at":%q},
					{"id":22,"user":{"login":"bob"},"path":"src/b.go","body":"answered","created_at":%q}
				]`, t1, t2)))
				return
			}
			if page == "2" {
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/api/pulls/7/comments?page=1&per_page=100>; rel="prev"`, srvURL))
				_, _ = w.Write([]byte(fmt.Sprintf(`[
					{"id":23,"user":{"login":"alice"},"path":"src/c.go","body":"follow up","created_at":%q}
				]`, t3)))
				return
			}
		case "/repos/acme/api/issues/7/comments":
			issueCalls.Add(1)
			if page == "" || page == "1" {
				if r.URL.Query().Get("per_page") != "100" {
					t.Errorf("issue comments missing per_page=100: %q", r.URL.RawQuery)
				}
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/api/issues/7/comments?page=2&per_page=100>; rel="next"`, srvURL))
				_, _ = w.Write([]byte(fmt.Sprintf(`[
					{"id":31,"user":{"login":"ci-bot[bot]"},"body":"build ok","created_at":%q},
					{"id":32,"user":{"login":"carol"},"body":"please check","created_at":%q}
				]`, t1, t2)))
				return
			}
			if page == "2" {
				_, _ = w.Write([]byte(fmt.Sprintf(`[
					{"id":33,"user":{"login":"alice"},"body":"fixed in latest","created_at":%q}
				]`, t3)))
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	srvURL = srv.URL

	st := newTestStore(t, "gh-pat", tok)
	f, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	var fg forge.Forge = f

	rc, err := fg.ListReviewComments(ctx, "acme/api", 7)
	if err != nil {
		t.Fatalf("ListReviewComments: %v", err)
	}
	if reviewCalls.Load() != 2 || len(rc) != 3 {
		t.Fatalf("review comments calls=%d len=%d (%+v)", reviewCalls.Load(), len(rc), rc)
	}
	wantT3, _ := time.Parse(time.RFC3339, t3)
	if rc[0].ID != 21 || rc[0].Author != "alice" || rc[0].Path != "src/a.go" || rc[0].Body != "check nil" ||
		rc[2].ID != 23 || rc[2].Path != "src/c.go" || !rc[2].CreatedAt.Equal(wantT3) {
		t.Fatalf("unexpected review comments: %+v", rc)
	}

	ic, err := fg.ListIssueComments(ctx, "acme/api", 7)
	if err != nil {
		t.Fatalf("ListIssueComments: %v", err)
	}
	if issueCalls.Load() != 2 || len(ic) != 3 {
		t.Fatalf("issue comments calls=%d len=%d (%+v)", issueCalls.Load(), len(ic), ic)
	}
	if ic[0].ID != 31 || ic[0].Author != "ci-bot[bot]" || ic[0].Path != "" || ic[0].Body != "build ok" ||
		ic[2].ID != 33 || ic[2].Author != "alice" || ic[2].Body != "fixed in latest" || !ic[2].CreatedAt.Equal(wantT3) {
		t.Fatalf("unexpected issue comments: %+v", ic)
	}
}

func TestListCommentsValidationAndTokenScrubbing(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("CmtErr77Q")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"message":"boom bearer %s"}`, tok)
	}))
	defer srv.Close()

	st := newTestStore(t, "gh-pat", tok)
	f, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	badCases := []struct {
		repo string
		pr   int
	}{
		{"badslug", 7},
		{"acme/api?state=open", 7},
		{"acme/api#frag", 7},
		{"acme/api", 0},
		{"acme/api", -2},
	}
	for _, bc := range badCases {
		before := hits.Load()
		if _, err := f.ListReviewComments(ctx, bc.repo, bc.pr); err == nil {
			t.Fatalf("ListReviewComments(%q, %d) expected validation error", bc.repo, bc.pr)
		}
		if _, err := f.ListIssueComments(ctx, bc.repo, bc.pr); err == nil {
			t.Fatalf("ListIssueComments(%q, %d) expected validation error", bc.repo, bc.pr)
		}
		if hits.Load() != before {
			t.Fatalf("validation hit HTTP server for (%q, %d)", bc.repo, bc.pr)
		}
	}

	if _, err := f.ListReviewComments(ctx, "acme/api", 7); err == nil {
		t.Fatal("ListReviewComments expected HTTP 500 error")
	} else if strings.Contains(err.Error(), tok) {
		t.Fatalf("ListReviewComments error leaked token: %v", err)
	}

	if _, err := f.ListIssueComments(ctx, "acme/api", 7); err == nil {
		t.Fatal("ListIssueComments expected HTTP 500 error")
	} else if strings.Contains(err.Error(), tok) {
		t.Fatalf("ListIssueComments error leaked token: %v", err)
	}
}

func TestListCommentsMetadataFields(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("CmtMeta99")
	t1 := "2026-03-01T10:00:00Z"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/api/pulls/7/comments":
			_, _ = w.Write([]byte(fmt.Sprintf(`[
				{"id":21,"user":{"login":"alice"},"path":"src/a.go","line":42,"original_line":30,"in_reply_to_id":10,"author_association":"OWNER","body":"reply with line","created_at":%q},
				{"id":22,"user":{"login":"bob"},"path":"src/b.go","line":0,"original_line":18,"in_reply_to_id":11,"author_association":"COLLABORATOR","body":"fallback to original_line","created_at":%q},
				{"id":23,"user":{"login":"carol"},"path":"src/c.go","original_line":7,"author_association":"MEMBER","body":"absent line falls back","created_at":%q}
			]`, t1, t1, t1)))
			return
		case "/repos/acme/api/issues/7/comments":
			_, _ = w.Write([]byte(fmt.Sprintf(`[
				{"id":31,"user":{"login":"alice"},"author_association":"OWNER","body":"/re-review","created_at":%q}
			]`, t1)))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	st := newTestStore(t, "gh-pat", tok)
	f, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	rc, err := f.ListReviewComments(ctx, "acme/api", 7)
	if err != nil {
		t.Fatalf("ListReviewComments: %v", err)
	}
	if len(rc) != 3 {
		t.Fatalf("len(rc) = %d, want 3", len(rc))
	}
	if rc[0].InReplyToID != 10 || rc[0].Line != 42 || rc[0].AuthorAssociation != "OWNER" {
		t.Fatalf("rc[0] metadata mismatch: %+v", rc[0])
	}
	if rc[1].InReplyToID != 11 || rc[1].Line != 18 || rc[1].AuthorAssociation != "COLLABORATOR" {
		t.Fatalf("rc[1] original_line fallback mismatch: %+v", rc[1])
	}
	if rc[2].InReplyToID != 0 || rc[2].Line != 7 || rc[2].AuthorAssociation != "MEMBER" {
		t.Fatalf("rc[2] absent line fallback mismatch: %+v", rc[2])
	}

	ic, err := f.ListIssueComments(ctx, "acme/api", 7)
	if err != nil {
		t.Fatalf("ListIssueComments: %v", err)
	}
	if len(ic) != 1 || ic[0].AuthorAssociation != "OWNER" {
		t.Fatalf("unexpected issue comment metadata: %+v", ic)
	}
}

func TestAddCommentReactionEndpointsValidationAndScrubbing(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("ReactTok55")
	var hits atomic.Int32
	var gotPaths []string
	var failErr atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if failErr.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprintf(w, `{"message":"denied bearer %s"}`, tok)
			return
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		var payload struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode reaction payload: %v", err)
		}
		if payload.Content != "eyes" {
			t.Errorf("payload.Content = %q, want %q", payload.Content, "eyes")
		}
		gotPaths = append(gotPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1,"content":"eyes"}`))
	}))
	defer srv.Close()

	st := newTestStore(t, "gh-pat", tok)
	f, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	// Validation must fail before hitting HTTP.
	badCases := []struct {
		repo     string
		id       int64
		reaction string
		isReview bool
	}{
		{"badslug", 21, "eyes", true},
		{"acme/api?x=1", 21, "eyes", false},
		{"acme/api", 0, "eyes", true},
		{"acme/api", -5, "eyes", false},
		{"acme/api", 21, "", true},
		{"acme/api", 21, "   ", false},
	}
	for _, bc := range badCases {
		if err := f.AddCommentReaction(ctx, bc.repo, bc.id, bc.reaction, bc.isReview); err == nil {
			t.Fatalf("AddCommentReaction(%q, %d, %q, %v) expected validation error", bc.repo, bc.id, bc.reaction, bc.isReview)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("validation hit HTTP server %d times", hits.Load())
	}

	if err := f.AddCommentReaction(ctx, "acme/api", 21, "eyes", true); err != nil {
		t.Fatalf("AddCommentReaction review comment: %v", err)
	}
	if err := f.AddCommentReaction(ctx, "acme/api", 31, "eyes", false); err != nil {
		t.Fatalf("AddCommentReaction issue comment: %v", err)
	}
	if len(gotPaths) != 2 ||
		gotPaths[0] != "/repos/acme/api/pulls/comments/21/reactions" ||
		gotPaths[1] != "/repos/acme/api/issues/comments/31/reactions" {
		t.Fatalf("unexpected reaction paths: %v", gotPaths)
	}

	failErr.Store(true)
	err = f.AddCommentReaction(ctx, "acme/api", 21, "eyes", true)
	if err == nil {
		t.Fatal("expected HTTP 403 error from AddCommentReaction")
	}
	if strings.Contains(err.Error(), tok) {
		t.Fatalf("AddCommentReaction error leaked token: %v", err)
	}
}
