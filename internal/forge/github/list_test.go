package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func TestListOpenPRsETagPaginationAndAssignee(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("ListOpen99")

	type reqLog struct {
		page        string
		rawQuery    string
		ifNoneMatch string
	}
	var mu sync.Mutex
	var logs []reqLog
	var forceErr atomic.Bool
	var srvURL string

	t1 := "2026-03-01T10:00:00Z"
	t2 := "2026-03-01T11:00:00Z"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/repos/acme/api/pulls" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Reset", "1700001234")
		if forceErr.Load() {
			w.Header().Set("X-RateLimit-Remaining", "4986")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "list boom " + tok})
			return
		}

		q := r.URL.Query()
		page := q.Get("page")
		inm := r.Header.Get("If-None-Match")
		mu.Lock()
		logs = append(logs, reqLog{page: page, rawQuery: r.URL.RawQuery, ifNoneMatch: inm})
		mu.Unlock()

		if page == "" || page == "1" {
			if q.Get("state") != "open" || q.Get("sort") != "updated" || q.Get("direction") != "desc" || q.Get("per_page") != "100" {
				t.Errorf("unexpected page 1 query %q", r.URL.RawQuery)
			}
			if inm == `"etag-v1"` {
				w.Header().Set("ETag", `"etag-v1"`)
				w.Header().Set("X-RateLimit-Remaining", "4987")
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-v1"`)
			w.Header().Set("X-RateLimit-Remaining", "4988")
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/api/pulls?state=open&per_page=100&sort=updated&direction=desc&page=2>; rel="next"`, srvURL))
			_, _ = w.Write([]byte(fmt.Sprintf(`[
				{"number":1,"title":"PR one","body":"Closes #10","draft":false,"updated_at":%q,"user":{"login":"dev1","type":"User"},"head":{"sha":"sha111","ref":"feat/one"},"base":{"ref":"v2"},"labels":[{"name":"go"}],"assignees":[{"login":"alice"}]},
				{"number":2,"title":"PR two","body":"","draft":true,"updated_at":%q,"user":{"login":"dev2","type":"User"},"head":{"sha":"sha222","ref":"wip/two"},"base":{"ref":"v2"},"labels":[],"assignees":[{"login":"bob"}]}
			]`, t1, t2)))
			return
		}
		if page == "2" {
			if inm != "" {
				t.Errorf("page 2 must not send If-None-Match, got %q", inm)
			}
			w.Header().Set("X-RateLimit-Remaining", "4988")
			_, _ = w.Write([]byte(fmt.Sprintf(`[
				{"number":3,"title":"Bot PR","body":"","draft":false,"updated_at":%q,"user":{"login":"dep[bot]","type":"Bot"},"head":{"sha":"sha333","ref":"deps/bump"},"base":{"ref":"v2"},"labels":[],"assignees":[]},
				{"number":4,"title":"PR four","body":"","draft":false,"updated_at":%q,"user":{"login":"dev4","type":"User"},"head":{"sha":"sha444","ref":"feat/four"},"base":{"ref":"v2"},"labels":[{"name":"no-review"}],"assignees":[{"login":"Alice"}]}
			]`, t1, t2)))
			return
		}
		t.Errorf("unexpected page %q", page)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	srvURL = srv.URL

	st := newTestStore(t, "gh-pat", tok)
	fg, err := github.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	// 1. Empty Assignee returns all 4 PRs across 2 pages and records ETag + RateLimit.
	resAll, err := fg.ListOpenPRs(ctx, "acme/api", forge.ListOptions{}, "")
	if err != nil {
		t.Fatalf("ListOpenPRs(all): %v", err)
	}
	if resAll.NotModified || resAll.ETag != `"etag-v1"` || len(resAll.PRs) != 4 {
		t.Fatalf("unexpected ListOpenPRs(all) result: %+v", resAll)
	}
	if resAll.RateLimit.CoreLimit != 5000 || resAll.RateLimit.CoreRemaining != 4988 || resAll.RateLimit.CoreResetAt != 1700001234 {
		t.Fatalf("unexpected RateLimit: %+v", resAll.RateLimit)
	}
	if resAll.PRs[0].Number != 1 || resAll.PRs[0].HeadSHA != "sha111" || !slices.Equal(resAll.PRs[0].Assignees, []string{"alice"}) ||
		!resAll.PRs[1].IsDraft || !resAll.PRs[2].AuthorIsBot {
		t.Fatalf("unexpected parsed PR fields: %+v", resAll.PRs)
	}

	// 2. Non-empty Assignee filters case-insensitively on client side.
	resFiltered, err := fg.ListOpenPRs(ctx, "acme/api", forge.ListOptions{Assignee: "ALICE"}, "")
	if err != nil {
		t.Fatalf("ListOpenPRs(assignee): %v", err)
	}
	if len(resFiltered.PRs) != 2 || resFiltered.PRs[0].Number != 1 || resFiltered.PRs[1].Number != 4 {
		t.Fatalf("unexpected assignee-filtered PRs: %+v", resFiltered.PRs)
	}

	// 3. Matching ETag returns NotModified: true on 304.
	res304, err := fg.ListOpenPRs(ctx, "acme/api", forge.ListOptions{}, `"etag-v1"`)
	if err != nil {
		t.Fatalf("ListOpenPRs(304): %v", err)
	}
	if !res304.NotModified || len(res304.PRs) != 0 || res304.RateLimit.CoreRemaining != 4987 {
		t.Fatalf("unexpected 304 result: %+v", res304)
	}
	mu.Lock()
	lastLog := logs[len(logs)-1]
	hitsBefore := len(logs)
	mu.Unlock()
	if lastLog.ifNoneMatch != `"etag-v1"` {
		t.Fatalf("expected If-None-Match header on 304 request, got %+v", lastLog)
	}

	// 4. Invalid repo slug fails before HTTP call; upstream 500 scrubs token.
	if _, err := fg.ListOpenPRs(ctx, "acme/api?bad=1", forge.ListOptions{}, ""); err == nil {
		t.Fatal("expected invalid repo slug error")
	}
	mu.Lock()
	hitsAfter := len(logs)
	mu.Unlock()
	if hitsAfter != hitsBefore {
		t.Fatalf("invalid repo slug hit HTTP server %d times", hitsAfter-hitsBefore)
	}

	forceErr.Store(true)
	_, err = fg.ListOpenPRs(ctx, "acme/api", forge.ListOptions{}, "")
	assertAppErrorScrubbed(t, err, tok)
}

func TestOnlyBaseMergesSince(t *testing.T) {
	ctx := context.Background()
	tok := syntheticPAT("MergeBase8")

	var hits atomic.Int32
	var forceErr atomic.Bool
	compareRoutes := map[string]string{
		"/repos/acme/api/compare/old111...new222": `{"commits":[{"sha":"new222","parents":[{"sha":"old111"},{"sha":"base100"}]}]}`,
		"/repos/acme/api/compare/v2...base100":    `{"status":"identical"}`,
		"/repos/acme/api/compare/old111...new333": `{"commits":[{"sha":"c1","parents":[{"sha":"old111"},{"sha":"base100"}]},{"sha":"new333","parents":[{"sha":"c1"},{"sha":"base101"}]}]}`,
		"/repos/acme/api/compare/v2...base101":    `{"status":"behind"}`,
		"/repos/acme/api/compare/old111...new444": `{"commits":[{"sha":"new444","parents":[{"sha":"old111"}]}]}`,
		"/repos/acme/api/compare/old111...new555": `{"commits":[{"sha":"c1","parents":[{"sha":"old111"},{"sha":"base100"}]},{"sha":"new555","parents":[{"sha":"c1"}]}]}`,
		"/repos/acme/api/compare/old111...new666": `{"commits":[{"sha":"new666","parents":[{"sha":"old111"},{"sha":"other999"}]}]}`,
		"/repos/acme/api/compare/v2...other999":   `{"status":"ahead"}`,
		"/repos/acme/api/compare/old111...new777": `{"commits":[]}`,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if forceErr.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "compare boom " + tok})
			return
		}
		if body, ok := compareRoutes[r.URL.Path]; ok {
			_, _ = w.Write([]byte(body))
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

	cases := []struct {
		name   string
		oldSHA string
		newSHA string
		want   bool
	}{
		{"single_identical_base_merge", "old111", "new222", true},
		{"multiple_behind_base_merges", "old111", "new333", true},
		{"single_non_merge_commit", "old111", "new444", false},
		{"merge_plus_new_commit", "old111", "new555", false},
		{"merge_from_non_base_branch", "old111", "new666", false},
		{"empty_commit_range", "old111", "new777", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fg.OnlyBaseMergesSince(ctx, "acme/api", "v2", tc.oldSHA, tc.newSHA)
			if err != nil {
				t.Fatalf("OnlyBaseMergesSince: %v", err)
			}
			if got != tc.want {
				t.Fatalf("OnlyBaseMergesSince = %v, want %v", got, tc.want)
			}
		})
	}

	before := hits.Load()
	if _, err := fg.OnlyBaseMergesSince(ctx, "acme/api#frag", "v2", "old111", "new222"); err == nil {
		t.Fatal("expected invalid repo slug error")
	}
	if hits.Load() != before {
		t.Fatalf("invalid repo slug hit HTTP server %d times", hits.Load()-before)
	}

	forceErr.Store(true)
	_, err = fg.OnlyBaseMergesSince(ctx, "acme/api", "v2", "old111", "new222")
	assertAppErrorScrubbed(t, err, tok)
}
