package githubissues_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
	"github.com/hanzhad/pr-auto-review/internal/tracker/githubissues"
	"github.com/hanzhad/pr-auto-review/internal/tracker/trackertest"
)

type issueFixture struct {
	Repo   string
	Number int
	Title  string
	State  string
	Body   string
	Status int
}

func syntheticTrackerPAT(seed string) string {
	return "tr-pat-" + strings.Repeat(seed, 3)
}

func syntheticTrackerInstToken(seed string) string {
	return "tr-inst-" + strings.Repeat(seed, 3)
}

func newTrackerTestStore(t *testing.T, name, val string) *secret.MemoryStore {
	t.Helper()
	st := secret.NewMemoryStore()
	if val != "" {
		if err := st.Set(context.Background(), name, []byte(val)); err != nil {
			t.Fatalf("store.Set(%s): %v", name, err)
		}
	}
	return st
}

func generateTrackerRSAKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE " + "KEY",
		Bytes: der,
	}))
}

func assertTrackerErrScrubbed(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected non-nil error")
	}
	msg := err.Error()
	pemBegin := "-----BEGIN " + "PRIVATE KEY-----"
	if strings.Contains(msg, pemBegin) {
		t.Fatalf("error leaked PEM header: %s", msg)
	}
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(msg, sec) {
			t.Fatalf("error leaked secret: %s", msg)
		}
		for _, line := range strings.Split(strings.ReplaceAll(sec, "\r\n", "\n"), "\n") {
			if len(line) >= 16 && strings.Contains(msg, line) {
				t.Fatalf("error leaked secret fragment: %s", msg)
			}
		}
	}
}

type trackerMockServer struct {
	srv          *httptest.Server
	mu           sync.Mutex
	token        string
	issues       map[string]issueFixture
	closingNodes []issueFixture
	fetchedKeys  []string
	graphqlHits  int
	userStatus   int
	gqlStatus    int
}

func newTrackerMockServer(t *testing.T, expectedTok string, fixtures []issueFixture, closingNodes []issueFixture) *trackerMockServer {
	t.Helper()
	m := &trackerMockServer{
		token:        expectedTok,
		issues:       make(map[string]issueFixture, len(fixtures)),
		closingNodes: slices.Clone(closingNodes),
		userStatus:   http.StatusOK,
		gqlStatus:    http.StatusOK,
	}
	for _, f := range fixtures {
		m.issues[fmt.Sprintf("%s#%d", f.Repo, f.Number)] = f
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+m.token {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad auth " + m.token})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			m.mu.Lock()
			st := m.userStatus
			m.mu.Unlock()
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = w.Write([]byte(`{"login":"tracker-user"}`))
			} else {
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "user err " + m.token})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			rawBody, _ := io.ReadAll(r.Body)
			var req struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(rawBody, &req)
			m.mu.Lock()
			m.graphqlHits++
			st := m.gqlStatus
			nodes := slices.Clone(m.closingNodes)
			m.mu.Unlock()
			if st != http.StatusOK {
				w.WriteHeader(st)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "gql err " + m.token})
				return
			}
			if strings.Contains(req.Query, "closingIssuesReferences") {
				outNodes := make([]map[string]any, 0, len(nodes))
				for _, n := range nodes {
					outNodes = append(outNodes, map[string]any{
						"number": n.Number,
						"title":  n.Title,
						"body":   n.Body,
						"state":  strings.ToUpper(n.State),
						"url":    fmt.Sprintf("https://github.com/%s/issues/%d", n.Repo, n.Number),
						"repository": map[string]string{
							"nameWithOwner": n.Repo,
						},
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"repository": map[string]any{
							"pullRequest": map[string]any{
								"closingIssuesReferences": map[string]any{
									"nodes": outNodes,
								},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"viewer": map[string]string{"login": "tracker-user"},
				},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/"):
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
			if len(parts) != 4 || parts[2] != "issues" {
				http.NotFound(w, r)
				return
			}
			num, err := strconv.Atoi(parts[3])
			if err != nil {
				http.NotFound(w, r)
				return
			}
			key := fmt.Sprintf("%s/%s#%d", parts[0], parts[1], num)
			m.mu.Lock()
			m.fetchedKeys = append(m.fetchedKeys, key)
			fix, ok := m.issues[key]
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
			st := fix.Status
			if st == 0 {
				st = http.StatusOK
			}
			w.WriteHeader(st)
			if st != http.StatusOK {
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "issue error " + m.token})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   fix.Number,
				"title":    fix.Title,
				"body":     fix.Body,
				"state":    strings.ToLower(fix.State),
				"html_url": fmt.Sprintf("https://github.com/%s/issues/%d", fix.Repo, fix.Number),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func TestNewValidation(t *testing.T) {
	pat := syntheticTrackerPAT("ValKey1234")
	pemText := generateTrackerRSAKeyPEM(t)
	st := secret.NewMemoryStore()
	if err := st.Set(context.Background(), "gh-pat", []byte(pat)); err != nil {
		t.Fatalf("set pat: %v", err)
	}
	if err := st.Set(context.Background(), "gh-app-key", []byte(pemText)); err != nil {
		t.Fatalf("set app key: %v", err)
	}

	bad := []struct {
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
			name:    "unsupported-kind-linear",
			profile: model.AuthProfile{Kind: "linear", TokenSecret: "gh-pat"},
			store:   st,
		},
		{
			name:    "empty-kind",
			profile: model.AuthProfile{TokenSecret: "gh-pat"},
			store:   st,
		},
		{
			name:    "pat-missing-token-secret",
			profile: model.AuthProfile{Kind: "github-pat"},
			store:   st,
		},
		{
			name:    "app-zero-app-id",
			profile: model.AuthProfile{Kind: "github-app", AppID: 0, InstallationID: 84, PrivateKeySecret: "gh-app-key"},
			store:   st,
		},
		{
			name:    "app-negative-installation-id",
			profile: model.AuthProfile{Kind: "github-app", AppID: 42, InstallationID: -1, PrivateKeySecret: "gh-app-key"},
			store:   st,
		},
		{
			name:    "app-empty-private-key-secret",
			profile: model.AuthProfile{Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: " "},
			store:   st,
		},
		{
			name:    "invalid-base-url",
			profile: model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: "://bad"},
			store:   st,
		},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := githubissues.New(tc.profile, tc.store, nil); err == nil {
				t.Fatalf("githubissues.New(%s) expected error, got nil", tc.name)
			}
		})
	}

	// Contract check for SPEC §4.3 types and constructor with both auth profile kinds.
	_ = tracker.IssueRef{Key: "#12", Kind: "closing"}
	for _, prof := range []model.AuthProfile{
		{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: "http://127.0.0.1:1"},
		{Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: "gh-app-key", BaseURL: "http://127.0.0.1:1"},
		{Kind: "github-app", AppID: 42, InstallationID: 0, PrivateKeySecret: "gh-app-key", BaseURL: "http://127.0.0.1:1"},
	} {
		tr, err := githubissues.New(prof, st, nil)
		if err != nil {
			t.Fatalf("githubissues.New(%s): %v", prof.Kind, err)
		}
		var _ tracker.Tracker = tr
		if tr.Name() != "github-issues" {
			t.Fatalf("Name() = %q, want github-issues", tr.Name())
		}
	}
}

func TestResolveIssuesExtractionAndRendering(t *testing.T) {
	ctx := context.Background()
	pat := syntheticTrackerPAT("Extract987")

	closingBody := "Full closing body narrative.\n\nDetails: fix token cache race."
	parentBody := strings.Join([]string{
		"Unrelated background narrative should be omitted.",
		"",
		"## Acceptance Criteria",
		"- [ ] First acceptance criterion",
		"- [x] Second acceptance criterion",
		"",
		"## Notes",
		"Trailing non-acceptance prose should be omitted.",
	}, "\n")

	fixtures := []issueFixture{
		{Repo: "acme/api", Number: 12, Title: "Closing Issue Twelve", State: "open", Body: closingBody},
		{Repo: "other/lib", Number: 23, Title: "Cross Repo Closing", State: "open", Body: closingBody},
		{Repo: "acme/api", Number: 34, Title: "Parent Epic ThirtyFour", State: "open", Body: parentBody},
		{Repo: "other/lib", Number: 45, Title: "Cross Repo Parent", State: "closed", Body: parentBody},
		{Repo: "acme/api", Number: 56, Title: "Branch Hash Ref", State: "open", Body: parentBody},
	}

	t.Run("closing-keywords", func(t *testing.T) {
		keywords := []string{"closes", "close", "closed", "fixes", "fix", "fixed", "resolves", "resolve", "resolved"}
		mock := newTrackerMockServer(t, pat, fixtures, nil)
		st := newTrackerTestStore(t, "gh-pat", pat)
		tr, err := githubissues.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: mock.srv.URL}, st, mock.srv.Client())
		if err != nil {
			t.Fatalf("githubissues.New: %v", err)
		}

		for _, kw := range keywords {
			t.Run(kw, func(t *testing.T) {
				b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
					Repo:    "acme/api",
					PR:      7,
					Title:   "Keyword test",
					Body:    fmt.Sprintf("%s #12", kw),
					HeadRef: "feat/no-issue-here",
				})
				if err != nil {
					t.Fatalf("ResolveIssues(%s): %v", kw, err)
				}
				if b.Fetched != 1 {
					t.Fatalf("Fetched = %d, want 1", b.Fetched)
				}
				if !strings.Contains(b.Markdown, "Closing Issue Twelve") || !strings.Contains(b.Markdown, "fix token cache race.") {
					t.Fatalf("expected full closing body in Markdown for %q, got:\n%s", kw, b.Markdown)
				}
			})
		}
	})

	t.Run("related-keywords-and-urls", func(t *testing.T) {
		cases := []struct {
			name      string
			body      string
			wantTitle string
		}{
			{"part-of", "Part of #34", "Parent Epic ThirtyFour"},
			{"ref", "ref #34", "Parent Epic ThirtyFour"},
			{"refs-cross-repo", "refs other/lib#45", "Cross Repo Parent"},
			{"same-repo-url", "Context: https://github.com/acme/api/issues/34", "Parent Epic ThirtyFour"},
			{"cross-repo-url", "Context: https://github.com/other/lib/issues/45", "Cross Repo Parent"},
		}
		mock := newTrackerMockServer(t, pat, fixtures, nil)
		st := newTrackerTestStore(t, "gh-pat", pat)
		tr, err := githubissues.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: mock.srv.URL}, st, mock.srv.Client())
		if err != nil {
			t.Fatalf("githubissues.New: %v", err)
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
					Repo:    "acme/api",
					PR:      8,
					Title:   "Related test",
					Body:    tc.body,
					HeadRef: "feat/clean-branch",
				})
				if err != nil {
					t.Fatalf("ResolveIssues: %v", err)
				}
				if b.Fetched != 1 {
					t.Fatalf("Fetched = %d, want 1", b.Fetched)
				}
				if !strings.Contains(b.Markdown, tc.wantTitle) ||
					!strings.Contains(b.Markdown, "First acceptance criterion") ||
					!strings.Contains(b.Markdown, "Second acceptance criterion") {
					t.Fatalf("related Markdown missing title or acceptance items:\n%s", b.Markdown)
				}
				if strings.Contains(b.Markdown, "Unrelated background narrative should be omitted.") ||
					strings.Contains(b.Markdown, "Trailing non-acceptance prose should be omitted.") {
					t.Fatalf("related Markdown should omit non-acceptance prose:\n%s", b.Markdown)
				}
			})
		}
	})

	t.Run("headref-extraction", func(t *testing.T) {
		cases := []struct {
			headRef   string
			wantKey   string
			wantTitle string
		}{
			{"12-feat", "#12", "Closing Issue Twelve"},
			{"feat/issue-34-foo", "#34", "Parent Epic ThirtyFour"},
			{"fix/gh56", "#56", "Branch Hash Ref"},
			{"topic-#56", "#56", "Branch Hash Ref"},
		}
		branchFixtures := []issueFixture{
			{Repo: "acme/api", Number: 12, Title: "Closing Issue Twelve", State: "open", Body: parentBody},
			{Repo: "acme/api", Number: 34, Title: "Parent Epic ThirtyFour", State: "open", Body: parentBody},
			{Repo: "acme/api", Number: 56, Title: "Branch Hash Ref", State: "open", Body: parentBody},
		}
		mock := newTrackerMockServer(t, pat, branchFixtures, nil)
		st := newTrackerTestStore(t, "gh-pat", pat)
		tr, err := githubissues.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: mock.srv.URL}, st, mock.srv.Client())
		if err != nil {
			t.Fatalf("githubissues.New: %v", err)
		}

		for _, tc := range cases {
			t.Run(tc.headRef, func(t *testing.T) {
				b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
					Repo:    "acme/api",
					PR:      9,
					Title:   "Branch test",
					Body:    "",
					HeadRef: tc.headRef,
				})
				if err != nil {
					t.Fatalf("ResolveIssues(%s): %v", tc.headRef, err)
				}
				if b.Fetched != 1 {
					t.Fatalf("Fetched = %d, want 1", b.Fetched)
				}
				if !strings.Contains(b.Markdown, tc.wantKey) ||
					!strings.Contains(b.Markdown, tc.wantTitle) ||
					!strings.Contains(b.Markdown, "First acceptance criterion") {
					t.Fatalf("branch %q Markdown missing expected key/title/acceptance:\n%s", tc.headRef, b.Markdown)
				}
				if strings.Contains(b.Markdown, "Unrelated background narrative should be omitted.") {
					t.Fatalf("branch ref should render as related (not full body):\n%s", b.Markdown)
				}
			})
		}
	})
}

func TestResolveIssuesRankingDedupCapUnreadableAndGraphQL(t *testing.T) {
	ctx := context.Background()
	pat := syntheticTrackerPAT("RankDedup7")

	closingBody := func(tag string) string { return "Full closing body for " + tag + "." }
	parentBody := "Ignored intro prose.\n\n## Acceptance Criteria\n- [ ] Parent checklist item\n"

	fixtures := []issueFixture{
		{Repo: "acme/api", Number: 11, Title: "Branch Parent Eleven", State: "open", Body: parentBody},
		{Repo: "acme/api", Number: 14, Title: "Closing Fourteen", State: "open", Body: closingBody("issue-14")},
		{Repo: "acme/api", Number: 18, Title: "GraphQL Closing Eighteen", State: "open", Body: closingBody("issue-18")},
		{Repo: "acme/api", Number: 22, Title: "Excess Related TwentyTwo", State: "open", Body: parentBody},
		{Repo: "other/lib", Number: 33, Title: "Excess Cross Repo ThirtyThree", State: "open", Body: parentBody},
		{Repo: "acme/api", Number: 44, Title: "Missing FortyFour", State: "open", Status: http.StatusNotFound},
		{Repo: "other/lib", Number: 45, Title: "Forbidden FortyFive", State: "open", Status: http.StatusForbidden},
		{Repo: "other/lib", Number: 55, Title: "Closing Cross Repo FiftyFive", State: "open", Body: closingBody("issue-55")},
	}

	t.Run("graphql-closing-normalization-and-dedup", func(t *testing.T) {
		closingNodes := []issueFixture{
			{Repo: "acme/api", Number: 14, Title: "Closing Fourteen", State: "open", Body: closingBody("issue-14")},
			{Repo: "acme/api", Number: 18, Title: "GraphQL Closing Eighteen", State: "open", Body: closingBody("issue-18")},
		}
		mock := newTrackerMockServer(t, pat, fixtures, closingNodes)
		st := newTrackerTestStore(t, "gh-pat", pat)
		tr, err := githubissues.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: mock.srv.URL}, st, mock.srv.Client())
		if err != nil {
			t.Fatalf("githubissues.New: %v", err)
		}

		b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
			Repo:    "acme/api",
			PR:      10,
			Title:   "Dedup and GraphQL",
			Body:    "Closes acme/api#14\nFixes #14\nPart of https://github.com/acme/api/issues/11",
			HeadRef: "11-branch-parent",
		})
		if err != nil {
			t.Fatalf("ResolveIssues: %v", err)
		}
		if b.Fetched != 3 || len(b.Additional) != 0 || len(b.Unreadable) != 0 {
			t.Fatalf("unexpected briefing counts: fetched=%d additional=%v unreadable=%v", b.Fetched, b.Additional, b.Unreadable)
		}
		if mock.graphqlHits < 1 {
			t.Fatal("expected GraphQL query for closingIssuesReferences")
		}
		// Same-repo acme/api#14 normalized to #14, and #18 from GraphQL has full body.
		if !strings.Contains(b.Markdown, "#14") || !strings.Contains(b.Markdown, "Full closing body for issue-14.") ||
			!strings.Contains(b.Markdown, "#18") || !strings.Contains(b.Markdown, "Full closing body for issue-18.") {
			t.Fatalf("expected full closing bodies for #14 and #18:\n%s", b.Markdown)
		}
		if !strings.Contains(b.Markdown, "Branch Parent Eleven") || !strings.Contains(b.Markdown, "Parent checklist item") ||
			strings.Contains(b.Markdown, "Ignored intro prose.") {
			t.Fatalf("expected related summary only for #11:\n%s", b.Markdown)
		}
		if strings.Contains(b.Markdown, "acme/api#14") {
			t.Fatalf("same-repo reference should normalize to #14:\n%s", b.Markdown)
		}
	})

	t.Run("closing-ranked-before-related-cap-3-and-additional", func(t *testing.T) {
		mock := newTrackerMockServer(t, pat, fixtures, nil)
		st := newTrackerTestStore(t, "gh-pat", pat)
		tr, err := githubissues.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: mock.srv.URL}, st, mock.srv.Client())
		if err != nil {
			t.Fatalf("githubissues.New: %v", err)
		}

		// Related refs appear BEFORE closing refs in HeadRef and Body, yet closing must rank first.
		b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
			Repo:    "acme/api",
			PR:      11,
			Title:   "Ranking and cap",
			Body:    "Part of #22\nRefs other/lib#33\nCloses #14\nFixes other/lib#55",
			HeadRef: "11-early-related",
		})
		if err != nil {
			t.Fatalf("ResolveIssues: %v", err)
		}
		if b.Fetched != 3 {
			t.Fatalf("Fetched = %d, want 3 (cap)", b.Fetched)
		}
		// Closing #14 & other/lib#55 must be fetched; excess related #22 and other/lib#33 must be in Additional.
		if !strings.Contains(b.Markdown, "Full closing body for issue-14.") ||
			!strings.Contains(b.Markdown, "Full closing body for issue-55.") {
			t.Fatalf("closing issues should be prioritized and rendered with full body:\n%s", b.Markdown)
		}
		if len(b.Additional) != 2 ||
			!slices.Contains(b.Additional, "#22") ||
			!slices.Contains(b.Additional, "other/lib#33") {
			t.Fatalf("Additional = %v, want [#22 other/lib#33]", b.Additional)
		}
		// Must not fetch excess issues over HTTP.
		for _, fetched := range mock.fetchedKeys {
			if fetched == "acme/api#22" || fetched == "other/lib#33" {
				t.Fatalf("fetched excess issue %s beyond cap of 3", fetched)
			}
		}
	})

	t.Run("unreadable-404-and-403-do-not-fail-resolve", func(t *testing.T) {
		mock := newTrackerMockServer(t, pat, fixtures, nil)
		st := newTrackerTestStore(t, "gh-pat", pat)
		tr, err := githubissues.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: mock.srv.URL}, st, mock.srv.Client())
		if err != nil {
			t.Fatalf("githubissues.New: %v", err)
		}

		b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
			Repo:    "acme/api",
			PR:      12,
			Title:   "Unreadable refs",
			Body:    "Closes #14\nCloses #44\nRef other/lib#45",
			HeadRef: "feat/unreadable",
		})
		if err != nil {
			t.Fatalf("ResolveIssues should not fail on 404/403 issues: %v", err)
		}
		if b.Fetched != 1 {
			t.Fatalf("Fetched = %d, want 1", b.Fetched)
		}
		if !slices.Contains(b.Unreadable, "#44") || !slices.Contains(b.Unreadable, "other/lib#45") {
			t.Fatalf("Unreadable = %v, want #44 and other/lib#45", b.Unreadable)
		}
		if !strings.Contains(b.Markdown, "Full closing body for issue-14.") {
			t.Fatalf("readable issue missing from Markdown:\n%s", b.Markdown)
		}
	})
}

func TestGitHubAppAuthHealthAndTokenScrubbing(t *testing.T) {
	ctx := context.Background()
	pemText := generateTrackerRSAKeyPEM(t)
	instTok := syntheticTrackerInstToken("AppTrack88")

	var appStatus atomic.Int32
	var gqlStatus atomic.Int32
	appStatus.Store(http.StatusOK)
	gqlStatus.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			st := int(appStatus.Load())
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = w.Write([]byte(`{"id":42,"slug":"tracker-app"}`))
			} else {
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "app rejected " + pemText})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      instTok,
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case r.Header.Get("Authorization") != "Bearer "+instTok:
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad token " + instTok})
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			st := int(gqlStatus.Load())
			w.WriteHeader(st)
			if st != http.StatusOK {
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "gql failed " + instTok})
				return
			}
			_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"tracker-app[bot]"},"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[]}}}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/issues/12":
			_, _ = w.Write([]byte(`{"number":12,"title":"App Issue","body":"App issue body","state":"open","html_url":"https://github.com/acme/api/issues/12"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := newTrackerTestStore(t, "app-key", pemText)
	tr, err := githubissues.New(model.AuthProfile{
		Kind:             "github-app",
		AppID:            42,
		InstallationID:   84,
		PrivateKeySecret: "app-key",
		BaseURL:          srv.URL,
	}, st, srv.Client())
	if err != nil {
		t.Fatalf("githubissues.New(github-app): %v", err)
	}

	if err := tr.Health(ctx); err != nil {
		t.Fatalf("github-app Health: %v", err)
	}

	b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
		Repo:  "acme/api",
		PR:    7,
		Title: "App tracker",
		Body:  "Closes #12",
	})
	if err != nil {
		t.Fatalf("github-app ResolveIssues: %v", err)
	}
	if b.Fetched != 1 || !strings.Contains(b.Markdown, "App issue body") {
		t.Fatalf("unexpected github-app briefing: %+v", b)
	}

	// Query/fragment injection in Repo must fail before HTTP.
	if _, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{Repo: "acme/api?bad=1", PR: 7}); err == nil {
		t.Fatal("expected error for invalid repo slug")
	}

	// Health failure scrubs secrets for both github-app and github-pat.
	appStatus.Store(http.StatusUnauthorized)
	gqlStatus.Store(http.StatusUnauthorized)
	err = tr.Health(ctx)
	assertTrackerErrScrubbed(t, err, pemText, instTok)

	pat := syntheticTrackerPAT("HlthFail99")
	mock := newTrackerMockServer(t, pat, nil, nil)
	patStore := newTrackerTestStore(t, "gh-pat", pat)
	patTr, err := githubissues.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: mock.srv.URL}, patStore, mock.srv.Client())
	if err != nil {
		t.Fatalf("githubissues.New(github-pat): %v", err)
	}
	if err := patTr.Health(ctx); err != nil {
		t.Fatalf("github-pat Health: %v", err)
	}

	mock.mu.Lock()
	mock.userStatus = http.StatusUnauthorized
	mock.gqlStatus = http.StatusUnauthorized
	mock.mu.Unlock()
	err = patTr.Health(ctx)
	assertTrackerErrScrubbed(t, err, pat)

	emptyTr, err := githubissues.New(model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: mock.srv.URL}, secret.NewMemoryStore(), mock.srv.Client())
	if err == nil {
		if err = emptyTr.Health(ctx); !errors.Is(err, model.ErrSecretNotFound) {
			t.Fatalf("missing secret Health err = %v, want ErrSecretNotFound", err)
		}
	} else if !errors.Is(err, model.ErrSecretNotFound) {
		t.Fatalf("missing secret New err = %v, want ErrSecretNotFound", err)
	}
}

func TestGitHubIssuesZeroMatchAnd5xxContractExpectations(t *testing.T) {
	ctx := context.Background()
	pat := syntheticTrackerPAT("Expect5xx1")
	mock := newTrackerMockServer(t, pat, nil, nil)
	st := newTrackerTestStore(t, "gh-pat", pat)
	tr, err := githubissues.New(model.AuthProfile{
		Kind:        "github-pat",
		TokenSecret: "gh-pat",
		BaseURL:     mock.srv.URL,
	}, st, mock.srv.Client())
	if err != nil {
		t.Fatalf("githubissues.New: %v", err)
	}
	if got := tr.Name(); got != "github-issues" {
		t.Fatalf("Name() = %q, want github-issues", got)
	}

	b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
		Repo:    "acme/api",
		PR:      0,
		Title:   "Docs update only",
		Body:    "No linked issue references.",
		HeadRef: "docs/cleanup",
	})
	if err != nil {
		t.Fatalf("ResolveIssues(zero-match): %v", err)
	}
	if b.Fetched != 0 || len(b.Additional) != 0 || len(b.Unreadable) != 0 || b.Markdown != "" {
		t.Fatalf("expected empty TaskBriefing, got %+v", b)
	}
	mock.mu.Lock()
	hits := mock.graphqlHits + len(mock.fetchedKeys)
	mock.mu.Unlock()
	if hits != 0 {
		t.Fatalf("zero-match ResolveIssues made %d HTTP calls, want 0", hits)
	}

	mock.mu.Lock()
	mock.userStatus = http.StatusBadGateway
	mock.gqlStatus = http.StatusBadGateway
	mock.mu.Unlock()
	err = tr.Health(ctx)
	assertTrackerErrScrubbed(t, err, pat)
}

func TestGitHubIssuesTrackerContract(t *testing.T) {
	pat := syntheticTrackerPAT("ContractPAT")
	pemText := generateTrackerRSAKeyPEM(t)

	cases := []struct {
		name    string
		profile func(string) model.AuthProfile
		secret  string
		secrets []string
		secName string
	}{
		{
			name:    "github-pat",
			secName: "gh-pat",
			secret:  pat,
			secrets: []string{pat},
			profile: func(base string) model.AuthProfile {
				return model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: base}
			},
		},
		{
			name:    "github-app",
			secName: "gh-app-key",
			secret:  pemText,
			secrets: []string{pemText, "tr-inst-fixture-tok"},
			profile: func(base string) model.AuthProfile {
				return model.AuthProfile{
					Kind: "github-app", AppID: 42, InstallationID: 84,
					PrivateKeySecret: "gh-app-key", BaseURL: base,
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trackertest.RunContract(t, trackertest.ContractConfig{
				Name: "github-issues",
				NewAdapter: func(t *testing.T, srv *trackertest.FixtureServer) tracker.Tracker {
					st := newTrackerTestStore(t, tc.secName, tc.secret)
					tr, err := githubissues.New(tc.profile(srv.URL), st, srv.Client())
					if err != nil {
						t.Fatalf("githubissues.New(%s): %v", tc.name, err)
					}
					return tr
				},
				NewMissingSecret: func(t *testing.T, srv *trackertest.FixtureServer) tracker.Tracker {
					tr, err := githubissues.New(tc.profile(srv.URL), secret.NewMemoryStore(), srv.Client())
					if err != nil {
						t.Fatalf("githubissues.New(missing %s): %v", tc.name, err)
					}
					return tr
				},
				SamplePRTitle:  "Refactor auth flow",
				SamplePRBody:   "Closes #12\nCloses #12\nFixes other/lib#15\nPart of #21\nRefs #22\nRefs other/lib#23",
				SampleHeadRef:  "21-auth-flow",
				ExpectedIDs:    []string{"#12", "other/lib#15", "#21"},
				OverflowIDs:    []string{"#22", "other/lib#23"},
				UnreadableID:   "#44",
				UnreadableBody: "Closes #44",
				SecretValues:   tc.secrets,
			})
		})
	}
}

func TestGitHubAppAutoDiscoveryHealthAndCrossRepo(t *testing.T) {
	ctx := context.Background()
	pemText := generateTrackerRSAKeyPEM(t)
	tokAcme := syntheticTrackerInstToken("Acme101")
	tokOther := syntheticTrackerInstToken("Other202")

	var appStatus atomic.Int32
	appStatus.Store(http.StatusOK)
	var instCalls, gqlCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			st := int(appStatus.Load())
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = w.Write([]byte(`{"id":42,"slug":"tracker-app"}`))
			} else {
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "app rejected " + pemText})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
			instCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 101, "account": map[string]any{"login": "acme"}},
				{"id": 202, "account": map[string]any{"login": "other"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/101/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": tokAcme, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/202/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": tokOther, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			if r.Header.Get("Authorization") != "Bearer "+tokAcme {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			gqlCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[]}}}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/issues/12":
			if r.Header.Get("Authorization") != "Bearer "+tokAcme {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"number":12,"title":"Acme Issue","body":"Acme body","state":"open"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/other/lib/issues/45":
			if r.Header.Get("Authorization") != "Bearer "+tokOther {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"number":45,"title":"Other Issue","body":"## Acceptance Criteria\n- [ ] Cross-owner token works","state":"open"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := newTrackerTestStore(t, "app-key", pemText)
	tr, err := githubissues.New(model.AuthProfile{
		Kind:             "github-app",
		AppID:            42,
		PrivateKeySecret: "app-key",
		BaseURL:          srv.URL,
	}, st, srv.Client())
	if err != nil {
		t.Fatalf("githubissues.New: %v", err)
	}

	// Health validates GET /app without requiring a pinned installation_id or GraphQL viewer query.
	if err := tr.Health(ctx); err != nil {
		t.Fatalf("Health without installation_id: %v", err)
	}
	if instCalls.Load() != 0 || gqlCalls.Load() != 0 {
		t.Fatalf("Health unexpectedly called installations=%d gql=%d", instCalls.Load(), gqlCalls.Load())
	}

	// ResolveIssues passes repo/owner context for both primary repo GraphQL/REST and cross-repo issues.
	b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
		Repo:  "acme/api",
		PR:    7,
		Title: "Cross-owner test",
		Body:  "Closes #12\nRefs other/lib#45",
	})
	if err != nil {
		t.Fatalf("ResolveIssues: %v", err)
	}
	if b.Fetched != 2 || !strings.Contains(b.Markdown, "Acme body") || !strings.Contains(b.Markdown, "Cross-owner token works") {
		t.Fatalf("unexpected briefing: %+v", b)
	}

	appStatus.Store(http.StatusUnauthorized)
	err = tr.Health(ctx)
	assertTrackerErrScrubbed(t, err, pemText, tokAcme, tokOther)
}
