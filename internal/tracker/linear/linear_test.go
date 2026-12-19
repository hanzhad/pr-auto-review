package linear_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
	"github.com/hanzhad/pr-auto-review/internal/tracker/linear"
	"github.com/hanzhad/pr-auto-review/internal/tracker/trackertest"
)

type linearIssueFixture struct {
	Identifier  string
	Title       string
	State       string
	Description string
	URL         string
	Labels      []string
	ReturnNull  bool
	GQLStatus   int
	GQLError    string
}

func syntheticLinearAPIKey(seed string) string {
	return "lin_" + "api_" + strings.Repeat(seed, 3)
}

func syntheticLinearOAuthToken(seed string) string {
	return "lin_" + "oauth_" + strings.Repeat(seed, 3)
}

func newLinearStore(t *testing.T, name, val string) *secret.MemoryStore {
	t.Helper()
	st := secret.NewMemoryStore()
	if val != "" {
		if err := st.Set(context.Background(), name, []byte(val)); err != nil {
			t.Fatalf("store.Set(%s): %v", name, err)
		}
	}
	return st
}

func assertLinearErrScrubbed(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected non-nil error")
	}
	msg := err.Error()
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(msg, sec) {
			t.Fatalf("error leaked secret: %s", msg)
		}
	}
	if strings.Contains(msg, "lin_"+"api_") || strings.Contains(msg, "lin_"+"oauth_") {
		t.Fatalf("error leaked Linear token prefix: %s", msg)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

type linearMockServer struct {
	srv          *httptest.Server
	mu           sync.Mutex
	expectedAuth string
	issues       map[string]linearIssueFixture
	requested    []string
	viewerCalls  int
	viewerStatus int
	viewerErr    string
	authHeaders  []string
}

func newLinearMockServer(t *testing.T, expectedAuth string, fixtures []linearIssueFixture) *linearMockServer {
	t.Helper()
	m := &linearMockServer{
		expectedAuth: expectedAuth,
		issues:       make(map[string]linearIssueFixture, len(fixtures)),
		viewerStatus: http.StatusOK,
	}
	for _, f := range fixtures {
		m.issues[f.Identifier] = f
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		m.mu.Lock()
		m.authHeaders = append(m.authHeaders, auth)
		m.mu.Unlock()

		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if auth != m.expectedAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]string{{"message": "unauthorized with " + m.expectedAuth}},
			})
			return
		}
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.Unmarshal(rawBody, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		if strings.Contains(req.Query, "viewer") {
			m.mu.Lock()
			m.viewerCalls++
			st := m.viewerStatus
			errMsg := m.viewerErr
			m.mu.Unlock()
			if st != http.StatusOK {
				w.WriteHeader(st)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]string{{"message": errMsg}},
				})
				return
			}
			if errMsg != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]string{{"message": errMsg}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"viewer": map[string]any{"id": "viewer-1", "name": "Linear Bot"},
				},
			})
			return
		}

		if strings.Contains(req.Query, "issue") {
			var key string
			for _, v := range req.Variables {
				if s, ok := v.(string); ok && s != "" {
					key = s
					break
				}
			}
			m.mu.Lock()
			m.requested = append(m.requested, key)
			fix, ok := m.issues[key]
			m.mu.Unlock()

			if !ok || fix.ReturnNull {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"issue": nil},
				})
				return
			}
			if fix.GQLStatus != 0 && fix.GQLStatus != http.StatusOK {
				w.WriteHeader(fix.GQLStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]string{{"message": fix.GQLError}},
				})
				return
			}
			if fix.GQLError != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]string{{"message": fix.GQLError}},
				})
				return
			}
			labelNodes := make([]map[string]string, 0, len(fix.Labels))
			for _, lbl := range fix.Labels {
				labelNodes = append(labelNodes, map[string]string{"name": lbl})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"issue": map[string]any{
						"id":          "uuid-" + fix.Identifier,
						"identifier":  fix.Identifier,
						"title":       fix.Title,
						"description": fix.Description,
						"url":         fix.URL,
						"state":       map[string]string{"name": fix.State},
						"labels":      map[string]any{"nodes": labelNodes},
					},
				},
			})
			return
		}

		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func TestNewValidationAndDefaultEndpoint(t *testing.T) {
	apiKey := syntheticLinearAPIKey("ValKey01")
	st := newLinearStore(t, "lin-key", apiKey)

	bad := []struct {
		name    string
		profile model.AuthProfile
		store   secret.Store
	}{
		{
			name:    "nil-store",
			profile: model.AuthProfile{Kind: "linear", TokenSecret: "lin-key"},
			store:   nil,
		},
		{
			name:    "empty-kind",
			profile: model.AuthProfile{TokenSecret: "lin-key"},
			store:   st,
		},
		{
			name:    "unsupported-kind-github-pat",
			profile: model.AuthProfile{Kind: "github-pat", TokenSecret: "lin-key"},
			store:   st,
		},
		{
			name:    "missing-token-secret",
			profile: model.AuthProfile{Kind: "linear"},
			store:   st,
		},
		{
			name:    "whitespace-token-secret",
			profile: model.AuthProfile{Kind: "linear", TokenSecret: "   "},
			store:   st,
		},
		{
			name:    "invalid-endpoint-parse",
			profile: model.AuthProfile{Kind: "linear", TokenSecret: "lin-key", Endpoint: "://bad"},
			store:   st,
		},
		{
			name:    "invalid-endpoint-no-scheme",
			profile: model.AuthProfile{Kind: "linear", TokenSecret: "lin-key", Endpoint: "api.linear.app/graphql"},
			store:   st,
		},
		{
			name:    "invalid-endpoint-no-host",
			profile: model.AuthProfile{Kind: "linear", TokenSecret: "lin-key", Endpoint: "https:///graphql"},
			store:   st,
		},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := linear.New(tc.profile, tc.store, nil); err == nil {
				t.Fatalf("linear.New(%s) expected error, got nil", tc.name)
			}
		})
	}

	// Empty Endpoint defaults to https://api.linear.app/graphql.
	var seenURL string
	var seenMethod string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seenURL = r.URL.String()
		seenMethod = r.Method
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":{"viewer":{"id":"v1","name":"Bot"}}}`)),
		}, nil
	})
	tr, err := linear.New(model.AuthProfile{Kind: "linear", TokenSecret: "lin-key"}, st, &http.Client{Transport: rt})
	if err != nil {
		t.Fatalf("linear.New(default endpoint): %v", err)
	}
	var _ tracker.Tracker = tr
	if tr.Name() != "linear" {
		t.Fatalf("Name() = %q, want linear", tr.Name())
	}
	if err := tr.Health(context.Background()); err != nil {
		t.Fatalf("Health(default endpoint): %v", err)
	}
	if seenMethod != http.MethodPost || seenURL != "https://api.linear.app/graphql" {
		t.Fatalf("default GraphQL target = %s %s, want POST https://api.linear.app/graphql", seenMethod, seenURL)
	}
}

func TestAuthorizationHeaders(t *testing.T) {
	ctx := context.Background()
	apiKey := syntheticLinearAPIKey("AuthRaw11")
	oauthPref := syntheticLinearOAuthToken("AuthPref22")
	oauthFlag := "plain-oauth-token-" + strings.Repeat("AuthFlag33", 2)

	cases := []struct {
		name         string
		token        string
		oauth        bool
		expectedAuth string
	}{
		{
			name:         "api-key-raw-header",
			token:        apiKey,
			oauth:        false,
			expectedAuth: apiKey,
		},
		{
			name:         "oauth-flag-bearer-header",
			token:        oauthFlag,
			oauth:        true,
			expectedAuth: "Bearer " + oauthFlag,
		},
		{
			name:         "oauth-prefix-bearer-header",
			token:        oauthPref,
			oauth:        false,
			expectedAuth: "Bearer " + oauthPref,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newLinearMockServer(t, tc.expectedAuth, []linearIssueFixture{
				{
					Identifier:  "ENG-12",
					Title:       "Auth check issue",
					State:       "In Progress",
					Description: "Verify authorization header.",
					URL:         "https://linear.app/acme/issue/ENG-12",
				},
			})
			st := newLinearStore(t, "lin-sec", tc.token)
			tr, err := linear.New(model.AuthProfile{
				Kind:        "linear",
				TokenSecret: "lin-sec",
				Endpoint:    mock.srv.URL,
				OAuth:       tc.oauth,
			}, st, mock.srv.Client())
			if err != nil {
				t.Fatalf("linear.New: %v", err)
			}

			if err := tr.Health(ctx); err != nil {
				t.Fatalf("Health: %v", err)
			}
			b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
				Repo:    "acme/api",
				PR:      7,
				Title:   "ENG-12 header verification",
				HeadRef: "feat/auth-header",
			})
			if err != nil {
				t.Fatalf("ResolveIssues: %v", err)
			}
			if b.Fetched != 1 {
				t.Fatalf("Fetched = %d, want 1", b.Fetched)
			}
			mock.mu.Lock()
			headers := slices.Clone(mock.authHeaders)
			mock.mu.Unlock()
			if len(headers) < 2 {
				t.Fatalf("expected >= 2 GraphQL requests, got %d", len(headers))
			}
			for _, h := range headers {
				if h != tc.expectedAuth {
					t.Fatalf("Authorization header = %q, want %q", h, tc.expectedAuth)
				}
			}
		})
	}
}

func TestResolveIssuesExtractionDedupOrderAndCap(t *testing.T) {
	ctx := context.Background()
	apiKey := syntheticLinearAPIKey("Extract44")

	fixtures := []linearIssueFixture{
		{
			Identifier:  "ENG-12",
			Title:       "Token cache invalidation",
			State:       "In Progress",
			Description: "Invalidate cached installation tokens on rotation.",
			URL:         "https://linear.app/acme/issue/ENG-12",
			Labels:      []string{"security"},
		},
		{
			Identifier:  "OPS2-34",
			Title:       "Enforce read-only scratch",
			State:       "Todo",
			Description: "Keep reviewer sandbox read-only.",
			URL:         "https://linear.app/acme/issue/OPS2-34",
		},
		{
			Identifier:  "QA-56",
			Title:       "Verify CLI briefing output",
			State:       "In Review",
			Description: "Check markdown and JSON outputs.",
			URL:         "https://linear.app/acme/issue/QA-56",
		},
		{
			Identifier:  "INFRA-77",
			Title:       "Excess issue one",
			State:       "Backlog",
			Description: "Should not be fetched.",
		},
		{
			Identifier:  "SEC-88",
			Title:       "Excess issue two",
			State:       "Backlog",
			Description: "Should not be fetched.",
		},
		{
			Identifier:  "PLAT-90",
			Title:       "Excess headref issue",
			State:       "Backlog",
			Description: "Should not be fetched.",
		},
		{
			Identifier:  "CORE-42",
			Title:       "Branch only issue",
			State:       "In Progress",
			Description: "Extracted strictly from HeadRef.",
			URL:         "https://linear.app/acme/issue/CORE-42",
		},
	}

	mock := newLinearMockServer(t, apiKey, fixtures)
	st := newLinearStore(t, "lin-sec", apiKey)
	tr, err := linear.New(model.AuthProfile{
		Kind:        "linear",
		TokenSecret: "lin-sec",
		Endpoint:    mock.srv.URL,
	}, st, mock.srv.Client())
	if err != nil {
		t.Fatalf("linear.New: %v", err)
	}

	t.Run("extract-order-dedup-cap-3", func(t *testing.T) {
		b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
			Repo:    "acme/api",
			PR:      14,
			Title:   "[ENG-12] Migrate OPS2-34 adapter",
			Body:    "Refs ENG-12 again and QA-56.\nExcess: INFRA-77, SEC-88.\nIgnore eng-99, A-1, ABCDEFGHIJK-1, ENG-.",
			HeadRef: "feat/QA-56-PLAT-90",
		})
		if err != nil {
			t.Fatalf("ResolveIssues: %v", err)
		}
		if b.Fetched != 3 {
			t.Fatalf("Fetched = %d, want 3", b.Fetched)
		}
		if len(b.Unreadable) != 0 {
			t.Fatalf("Unreadable = %v, want empty", b.Unreadable)
		}
		wantAdditional := []string{"INFRA-77", "SEC-88", "PLAT-90"}
		if !slices.Equal(b.Additional, wantAdditional) {
			t.Fatalf("Additional = %v, want %v", b.Additional, wantAdditional)
		}

		mock.mu.Lock()
		gotReq := slices.Clone(mock.requested)
		mock.mu.Unlock()
		wantReq := []string{"ENG-12", "OPS2-34", "QA-56"}
		if !slices.Equal(gotReq, wantReq) {
			t.Fatalf("GraphQL requested keys = %v, want %v", gotReq, wantReq)
		}

		for _, want := range []string{
			"ENG-12", "Token cache invalidation", "In Progress", "Invalidate cached installation tokens on rotation.",
			"OPS2-34", "Enforce read-only scratch",
			"QA-56", "Verify CLI briefing output",
			"INFRA-77", "SEC-88", "PLAT-90",
		} {
			if !strings.Contains(b.Markdown, want) {
				t.Fatalf("Markdown missing %q:\n%s", want, b.Markdown)
			}
		}
		for _, forbidden := range []string{"Should not be fetched.", "eng-99", "A-1", "ABCDEFGHIJK-1"} {
			if strings.Contains(b.Markdown, forbidden) {
				t.Fatalf("Markdown unexpectedly contained %q:\n%s", forbidden, b.Markdown)
			}
		}
	})

	t.Run("headref-only-extraction", func(t *testing.T) {
		mock.mu.Lock()
		mock.requested = nil
		mock.mu.Unlock()

		b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
			Repo:    "acme/api",
			PR:      15,
			Title:   "Fix auth check",
			Body:    "No issue keys here.",
			HeadRef: "fix/CORE-42-guard",
		})
		if err != nil {
			t.Fatalf("ResolveIssues: %v", err)
		}
		if b.Fetched != 1 {
			t.Fatalf("Fetched = %d, want 1", b.Fetched)
		}
		if !strings.Contains(b.Markdown, "CORE-42") || !strings.Contains(b.Markdown, "Branch only issue") {
			t.Fatalf("Markdown missing HeadRef issue:\n%s", b.Markdown)
		}
	})

	t.Run("no-keys-zero-graphql-calls", func(t *testing.T) {
		mock.mu.Lock()
		mock.requested = nil
		mock.mu.Unlock()

		b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
			Repo:    "acme/api",
			PR:      16,
			Title:   "Docs update",
			Body:    "Closes #12",
			HeadRef: "docs/cleanup",
		})
		if err != nil {
			t.Fatalf("ResolveIssues: %v", err)
		}
		if b.Fetched != 0 || len(b.Additional) != 0 || len(b.Unreadable) != 0 {
			t.Fatalf("unexpected non-empty briefing: %+v", b)
		}
		mock.mu.Lock()
		n := len(mock.requested)
		mock.mu.Unlock()
		if n != 0 {
			t.Fatalf("expected 0 GraphQL issue queries, got %d", n)
		}
	})
}

func TestResolveIssuesUnreadableAndErrors(t *testing.T) {
	ctx := context.Background()
	apiKey := syntheticLinearAPIKey("Unreadable55")

	fixtures := []linearIssueFixture{
		{
			Identifier:  "ENG-41",
			Title:       "Readable issue",
			State:       "In Progress",
			Description: "Readable issue body.",
		},
		{
			Identifier: "ENG-40",
			ReturnNull: true,
		},
		{
			Identifier: "ENG-42",
			GQLError:   "Entity not found using " + apiKey,
		},
		{
			Identifier: "ENG-44",
			GQLStatus:  http.StatusNotFound,
			GQLError:   "HTTP 404 secret echo " + apiKey,
		},
		{
			Identifier: "ENG-45",
			GQLStatus:  http.StatusInternalServerError,
			GQLError:   "HTTP 500 secret echo " + apiKey,
		},
	}

	mock := newLinearMockServer(t, apiKey, fixtures)
	st := newLinearStore(t, "lin-sec", apiKey)
	tr, err := linear.New(model.AuthProfile{
		Kind:        "linear",
		TokenSecret: "lin-sec",
		Endpoint:    mock.srv.URL,
	}, st, mock.srv.Client())
	if err != nil {
		t.Fatalf("linear.New: %v", err)
	}

	cases := []struct {
		name           string
		body           string
		wantFetched    int
		wantUnreadable []string
	}{
		{
			name:           "null-and-graphql-error",
			body:           "ENG-40 ENG-41 ENG-42",
			wantFetched:    1,
			wantUnreadable: []string{"ENG-40", "ENG-42"},
		},
		{
			name:           "http-404-and-500",
			body:           "ENG-44 ENG-41 ENG-45",
			wantFetched:    1,
			wantUnreadable: []string{"ENG-44", "ENG-45"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
				Repo:    "acme/api",
				PR:      17,
				Title:   "Unreadable test",
				Body:    tc.body,
				HeadRef: "feat/unreadable",
			})
			if err != nil {
				t.Fatalf("ResolveIssues should not fail on unreadable issues: %v", err)
			}
			if b.Fetched != tc.wantFetched {
				t.Fatalf("Fetched = %d, want %d", b.Fetched, tc.wantFetched)
			}
			if !slices.Equal(b.Unreadable, tc.wantUnreadable) {
				t.Fatalf("Unreadable = %v, want %v", b.Unreadable, tc.wantUnreadable)
			}
			if !strings.Contains(b.Markdown, "ENG-41") || !strings.Contains(b.Markdown, "Readable issue body.") {
				t.Fatalf("Markdown missing readable issue:\n%s", b.Markdown)
			}
			for _, u := range tc.wantUnreadable {
				if !strings.Contains(b.Markdown, u) {
					t.Fatalf("Markdown missing unreadable key %s:\n%s", u, b.Markdown)
				}
			}
			if strings.Contains(b.Markdown, apiKey) {
				t.Fatalf("Markdown leaked API key")
			}
		})
	}
}

func TestHealthAndTokenScrubbing(t *testing.T) {
	ctx := context.Background()

	t.Run("healthy-viewer-and-failures-scrub-api-key", func(t *testing.T) {
		apiKey := syntheticLinearAPIKey("HealthAPI66")
		mock := newLinearMockServer(t, apiKey, nil)
		st := newLinearStore(t, "lin-sec", apiKey)
		tr, err := linear.New(model.AuthProfile{
			Kind:        "linear",
			TokenSecret: "lin-sec",
			Endpoint:    mock.srv.URL,
		}, st, mock.srv.Client())
		if err != nil {
			t.Fatalf("linear.New: %v", err)
		}

		if err := tr.Health(ctx); err != nil {
			t.Fatalf("Health(ok): %v", err)
		}
		mock.mu.Lock()
		calls := mock.viewerCalls
		mock.viewerStatus = http.StatusOK
		mock.viewerErr = "graphql viewer failure " + apiKey
		mock.mu.Unlock()
		if calls != 1 {
			t.Fatalf("viewerCalls = %d, want 1", calls)
		}

		err = tr.Health(ctx)
		assertLinearErrScrubbed(t, err, apiKey)

		mock.mu.Lock()
		mock.viewerStatus = http.StatusUnauthorized
		mock.viewerErr = "unauthorized " + apiKey
		mock.mu.Unlock()
		err = tr.Health(ctx)
		assertLinearErrScrubbed(t, err, apiKey)
	})

	t.Run("oauth-token-scrubbed-on-http-500", func(t *testing.T) {
		oauthTok := syntheticLinearOAuthToken("HealthOAuth77")
		mock := newLinearMockServer(t, "Bearer "+oauthTok, nil)
		mock.viewerStatus = http.StatusInternalServerError
		mock.viewerErr = "server failure Bearer " + oauthTok
		st := newLinearStore(t, "lin-oauth", oauthTok)
		tr, err := linear.New(model.AuthProfile{
			Kind:        "linear",
			TokenSecret: "lin-oauth",
			Endpoint:    mock.srv.URL,
			OAuth:       true,
		}, st, mock.srv.Client())
		if err != nil {
			t.Fatalf("linear.New: %v", err)
		}

		err = tr.Health(ctx)
		assertLinearErrScrubbed(t, err, oauthTok)
	})

	t.Run("missing-secret-returns-err-secret-not-found", func(t *testing.T) {
		tr, err := linear.New(model.AuthProfile{
			Kind:        "linear",
			TokenSecret: "missing-lin-sec",
			Endpoint:    "http://127.0.0.1:1",
		}, secret.NewMemoryStore(), nil)
		if err == nil {
			if err = tr.Health(ctx); !errors.Is(err, model.ErrSecretNotFound) {
				t.Fatalf("missing secret Health err = %v, want ErrSecretNotFound", err)
			}
		} else if !errors.Is(err, model.ErrSecretNotFound) {
			t.Fatalf("missing secret New err = %v, want ErrSecretNotFound", err)
		}
	})

	t.Run("transport-error-scrubs-secret-in-url", func(t *testing.T) {
		apiKey := syntheticLinearAPIKey("TransErr88")
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("dial failed with token %s", apiKey)
		})
		st := newLinearStore(t, "lin-sec", apiKey)
		tr, err := linear.New(model.AuthProfile{
			Kind:        "linear",
			TokenSecret: "lin-sec",
			Endpoint:    "https://linear.example.com/graphql",
		}, st, &http.Client{Transport: rt})
		if err != nil {
			t.Fatalf("linear.New: %v", err)
		}
		err = tr.Health(ctx)
		assertLinearErrScrubbed(t, err, apiKey)
	})
}

func TestLinearZeroMatchAnd5xxContractExpectations(t *testing.T) {
	ctx := context.Background()
	apiKey := syntheticLinearAPIKey("Expect5xx2")
	mock := newLinearMockServer(t, apiKey, nil)
	st := newLinearStore(t, "lin-sec", apiKey)
	tr, err := linear.New(model.AuthProfile{
		Kind:        "linear",
		TokenSecret: "lin-sec",
		Endpoint:    mock.srv.URL,
	}, st, mock.srv.Client())
	if err != nil {
		t.Fatalf("linear.New: %v", err)
	}
	if got := tr.Name(); got != "linear" {
		t.Fatalf("Name() = %q, want linear", got)
	}

	b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{
		Repo:    "acme/api",
		PR:      7,
		Title:   "Docs update only",
		Body:    "No Linear issue keys here.",
		HeadRef: "docs/cleanup",
	})
	if err != nil {
		t.Fatalf("ResolveIssues(zero-match): %v", err)
	}
	if b.Fetched != 0 || len(b.Additional) != 0 || len(b.Unreadable) != 0 || b.Markdown != "" {
		t.Fatalf("expected empty TaskBriefing, got %+v", b)
	}
	mock.mu.Lock()
	calls := mock.viewerCalls + len(mock.requested) + len(mock.authHeaders)
	mock.mu.Unlock()
	if calls != 0 {
		t.Fatalf("zero-match ResolveIssues made %d HTTP calls, want 0", calls)
	}

	mock.mu.Lock()
	mock.viewerStatus = http.StatusBadGateway
	mock.viewerErr = "upstream 502 " + apiKey
	mock.mu.Unlock()
	err = tr.Health(ctx)
	assertLinearErrScrubbed(t, err, apiKey)
}

func TestLinearTrackerContract(t *testing.T) {
	apiKey := syntheticLinearAPIKey("ContractAPI")
	oauthTok := syntheticLinearOAuthToken("ContractOAuth")

	cases := []struct {
		name  string
		token string
		oauth bool
	}{
		{name: "api-key", token: apiKey, oauth: false},
		{name: "oauth", token: oauthTok, oauth: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trackertest.RunContract(t, trackertest.ContractConfig{
				Name: "linear",
				NewAdapter: func(t *testing.T, srv *trackertest.FixtureServer) tracker.Tracker {
					st := newLinearStore(t, "lin-sec", tc.token)
					tr, err := linear.New(model.AuthProfile{
						Kind: "linear", TokenSecret: "lin-sec", Endpoint: srv.URL, OAuth: tc.oauth,
					}, st, srv.Client())
					if err != nil {
						t.Fatalf("linear.New(%s): %v", tc.name, err)
					}
					return tr
				},
				NewMissingSecret: func(t *testing.T, srv *trackertest.FixtureServer) tracker.Tracker {
					tr, err := linear.New(model.AuthProfile{
						Kind: "linear", TokenSecret: "lin-sec", Endpoint: srv.URL, OAuth: tc.oauth,
					}, secret.NewMemoryStore(), srv.Client())
					if err != nil {
						t.Fatalf("linear.New(missing %s): %v", tc.name, err)
					}
					return tr
				},
				SamplePRTitle:  "[ENG-12] Migrate OPS2-34",
				SamplePRBody:   "Refs ENG-12, QA-56, INFRA-77, SEC-88.",
				SampleHeadRef:  "feat/QA-56-PLAT-90",
				ExpectedIDs:    []string{"ENG-12", "OPS2-34", "QA-56"},
				OverflowIDs:    []string{"INFRA-77", "SEC-88", "PLAT-90"},
				UnreadableID:   "ENG-44",
				UnreadableBody: "ENG-44",
				SecretValues:   []string{tc.token},
			})
		})
	}
}
