package github_test

import (
	"context"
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
