package trackertest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
)

const defaultInstToken = "tr-inst-fixture-tok"

// ContractConfig configures RunContract for a tracker.Tracker implementation.
type ContractConfig struct {
	Name             string
	NewAdapter       func(*testing.T, *FixtureServer) tracker.Tracker
	NewMissingSecret func(*testing.T, *FixtureServer) tracker.Tracker
	SetFaultStatus   func(int)
	Repo             string
	PR               int
	SamplePRTitle    string
	SamplePRBody     string
	SampleHeadRef    string
	ExpectedIDs      []string
	OverflowIDs      []string
	UnreadableID     string
	UnreadableBody   string
	SecretValues     []string
}

// IssueFixture defines a programmable issue response on FixtureServer.
type IssueFixture struct {
	Repo, Key, Title, State, Body, URL string
	Number, Status                     int
	Labels                             []string
	ReturnNull                         bool
}

// FixtureServer serves local GitHub Issues and Linear GraphQL fixtures over HTTP.
type FixtureServer struct {
	URL          string
	srv          *httptest.Server
	mu           sync.Mutex
	issues       map[string]IssueFixture
	secrets      []string
	forcedStatus int
	requests     int
	fetchedKeys  []string
}

// NewFixtureServer starts a local httptest.Server for tracker contract tests.
func NewFixtureServer(t *testing.T, secrets ...string) *FixtureServer {
	t.Helper()
	fs := &FixtureServer{issues: make(map[string]IssueFixture), secrets: slices.Clone(secrets)}
	fs.srv = httptest.NewServer(http.HandlerFunc(fs.serveHTTP))
	fs.URL = fs.srv.URL
	t.Cleanup(fs.Close)
	return fs
}

func (s *FixtureServer) Client() *http.Client { return s.srv.Client() }
func (s *FixtureServer) Close()               { s.srv.Close() }
func (s *FixtureServer) SetStatus(status int) { s.mu.Lock(); s.forcedStatus = status; s.mu.Unlock() }

func (s *FixtureServer) SetIssue(id string, fix IssueFixture) {
	s.mu.Lock()
	s.issues[id] = fix
	if fix.Repo != "" && fix.Number > 0 {
		s.issues[fmt.Sprintf("%s#%d", fix.Repo, fix.Number)] = fix
	}
	s.mu.Unlock()
}

func (s *FixtureServer) SetIssueStatus(id string, status int) {
	s.mu.Lock()
	if fix, ok := s.issues[id]; ok {
		fix.Status = status
		s.issues[id] = fix
	}
	s.mu.Unlock()
}

func (s *FixtureServer) ResetRequests() {
	s.mu.Lock()
	s.requests, s.fetchedKeys = 0, nil
	s.mu.Unlock()
}

func (s *FixtureServer) RequestCount() int { s.mu.Lock(); defer s.mu.Unlock(); return s.requests }

func (s *FixtureServer) FetchedKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.fetchedKeys)
}

func (s *FixtureServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests++
	forced, leak := s.forcedStatus, strings.Join(s.secrets, " ")
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if forced != 0 {
		w.WriteHeader(forced)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "forced failure " + leak,
			"errors":  []map[string]string{{"message": "forced failure " + leak}},
		})
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/user":
		_, _ = w.Write([]byte(`{"login":"tracker-user"}`))
	case r.Method == http.MethodGet && r.URL.Path == "/app":
		_, _ = w.Write([]byte(`{"id":42,"slug":"tracker-app"}`))
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/app/installations/") && strings.HasSuffix(r.URL.Path, "/access_tokens"):
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": defaultInstToken, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	case r.Method == http.MethodPost && (r.URL.Path == "/graphql" || r.URL.Path == "/"):
		s.serveGraphQL(w, r, leak)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/"):
		s.serveGitHubIssue(w, r, leak)
	default:
		http.NotFound(w, r)
	}
}

func (s *FixtureServer) serveGraphQL(w http.ResponseWriter, r *http.Request, leak string) {
	raw, err := io.ReadAll(r.Body)
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err != nil || json.Unmarshal(raw, &req) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if strings.Contains(req.Query, "closingIssuesReferences") {
		_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[]}}}}}`))
		return
	}
	if strings.Contains(req.Query, "viewer") {
		_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"viewer-1","login":"tracker-user","name":"Tracker Bot"}}}`))
		return
	}
	var id string
	for _, v := range req.Variables {
		if str, ok := v.(string); ok && str != "" {
			id = str
			break
		}
	}
	s.mu.Lock()
	s.fetchedKeys = append(s.fetchedKeys, id)
	fix, ok := s.issues[id]
	s.mu.Unlock()
	if !ok || fix.ReturnNull {
		_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
		return
	}
	if fix.Status >= 400 {
		w.WriteHeader(fix.Status)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"message": "issue error " + leak}}})
		return
	}
	labels := make([]map[string]string, 0, len(fix.Labels))
	for _, lbl := range fix.Labels {
		labels = append(labels, map[string]string{"name": lbl})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"issue": map[string]any{
		"id": "uuid-" + cmp.Or(fix.Key, id), "identifier": cmp.Or(fix.Key, id),
		"title": fix.Title, "description": fix.Body, "url": fix.URL,
		"state": map[string]string{"name": cmp.Or(fix.State, "Open")}, "labels": map[string]any{"nodes": labels},
	}}})
}

func (s *FixtureServer) serveGitHubIssue(w http.ResponseWriter, r *http.Request, leak string) {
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
	fullKey, shortKey := fmt.Sprintf("%s/%s#%d", parts[0], parts[1], num), fmt.Sprintf("#%d", num)
	s.mu.Lock()
	s.fetchedKeys = append(s.fetchedKeys, fullKey)
	fix, ok := s.issues[fullKey]
	if !ok {
		fix, ok = s.issues[shortKey]
	}
	s.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		return
	}
	if fix.Status >= 400 {
		w.WriteHeader(fix.Status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "issue error " + leak})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"number": cmp.Or(fix.Number, num), "title": fix.Title, "body": fix.Body,
		"state":    cmp.Or(strings.ToLower(fix.State), "open"),
		"html_url": cmp.Or(fix.URL, fmt.Sprintf("https://github.com/%s/%s/issues/%d", parts[0], parts[1], num)),
	})
}

// RunContract executes the shared behavioral contract suite against a tracker.Tracker adapter.
func RunContract(t *testing.T, cfg ContractConfig) {
	t.Helper()
	if cfg.Name == "" || cfg.NewAdapter == nil || len(cfg.ExpectedIDs) != 3 {
		t.Fatalf("invalid ContractConfig: name=%q expected=%d", cfg.Name, len(cfg.ExpectedIDs))
	}
	repo, pr := cmp.Or(cfg.Repo, "acme/api"), cmp.Or(cfg.PR, 7)
	srv := NewFixtureServer(t, cfg.SecretValues...)
	for _, id := range append(slices.Clone(cfg.ExpectedIDs), cfg.OverflowIDs...) {
		seedContractIssue(srv, repo, id, 0)
	}
	var unreadableKey string
	if cfg.UnreadableID != "" {
		unreadableKey = seedContractIssue(srv, repo, cfg.UnreadableID, http.StatusNotFound)
	}
	tr := cfg.NewAdapter(t, srv)
	setStatus := cfg.SetFaultStatus
	if setStatus == nil {
		setStatus = srv.SetStatus
	}
	ctx := context.Background()

	t.Run("stable-name", func(t *testing.T) {
		if g1, g2 := tr.Name(), tr.Name(); g1 == "" || g1 != cfg.Name || g1 != g2 {
			t.Fatalf("Name() = (%q, %q), want stable %q", g1, g2, cfg.Name)
		}
	})
	t.Run("health-valid", func(t *testing.T) {
		setStatus(0)
		if err := tr.Health(ctx); err != nil {
			t.Fatalf("Health(valid): %v", err)
		}
	})
	t.Run("resolve-extract-dedup-order-cap", func(t *testing.T) {
		setStatus(0)
		srv.ResetRequests()
		req := tracker.TrackerRequest{Repo: repo, PR: pr, Title: cfg.SamplePRTitle, Body: cfg.SamplePRBody, HeadRef: cfg.SampleHeadRef}
		b, err := tr.ResolveIssues(ctx, req)
		if err != nil || b.Fetched != 3 || len(b.Unreadable) != 0 || !slices.Equal(b.Additional, cfg.OverflowIDs) {
			t.Fatalf("briefing mismatch: err=%v fetched=%d unreadable=%v additional=%v want=%v", err, b.Fetched, b.Unreadable, b.Additional, cfg.OverflowIDs)
		}
		for _, id := range cfg.ExpectedIDs {
			if !strings.Contains(b.Markdown, id) || !strings.Contains(b.Markdown, "Issue "+id) {
				t.Fatalf("Markdown missing fetched issue %s:\n%s", id, b.Markdown)
			}
		}
		fetched := srv.FetchedKeys()
		for _, id := range cfg.OverflowIDs {
			if !strings.Contains(b.Markdown, id) || strings.Contains(b.Markdown, "Issue "+id) {
				t.Fatalf("Markdown overflow %s mismatch:\n%s", id, b.Markdown)
			}
			if full, _, _ := parseFixtureID(repo, id); slices.Contains(fetched, id) || slices.Contains(fetched, full) {
				t.Fatalf("overflow issue %s fetched over HTTP: %v", id, fetched)
			}
		}
		if b2, err := tr.ResolveIssues(ctx, req); err != nil || b2.Fetched != b.Fetched || !slices.Equal(b2.Additional, b.Additional) || b2.Markdown != b.Markdown {
			t.Fatalf("non-deterministic ResolveIssues: err=%v\n%s\nvs\n%s", err, b.Markdown, b2.Markdown)
		}
	})
	t.Run("zero-match-no-http", func(t *testing.T) {
		setStatus(0)
		srv.ResetRequests()
		b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{Repo: repo, PR: 0, Title: "Chore: docs cleanup", Body: "No linked task refs.", HeadRef: "docs/cleanup"})
		if err != nil || b.Fetched != 0 || len(b.Additional) != 0 || len(b.Unreadable) != 0 || b.Markdown != "" || srv.RequestCount() != 0 {
			t.Fatalf("expected empty zero-HTTP briefing, err=%v reqs=%d got=%+v", err, srv.RequestCount(), b)
		}
	})
	if cfg.UnreadableID != "" {
		t.Run("unreadable-missing-and-forbidden", func(t *testing.T) {
			setStatus(0)
			body := cmp.Or(cfg.UnreadableBody, "Refs "+cfg.UnreadableID)
			for _, st := range []int{http.StatusNotFound, http.StatusForbidden} {
				srv.SetIssueStatus(unreadableKey, st)
				b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{Repo: repo, PR: 0, Title: "Unreadable issue", Body: body, HeadRef: "feat/unreadable"})
				if err != nil || b.Fetched != 0 || !slices.Contains(b.Unreadable, cfg.UnreadableID) || !strings.Contains(b.Markdown, cfg.UnreadableID) {
					t.Fatalf("status=%d expected unreadable %s, err=%v got=%+v", st, cfg.UnreadableID, err, b)
				}
			}
		})
	}
	t.Run("fault-401-and-5xx-scrub-secrets", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusInternalServerError} {
			setStatus(status)
			AssertScrubbed(t, tr.Health(ctx), cfg.SecretValues...)
			if b, err := tr.ResolveIssues(ctx, tracker.TrackerRequest{Repo: repo, PR: pr, Title: cfg.SamplePRTitle, Body: cfg.SamplePRBody, HeadRef: cfg.SampleHeadRef}); err != nil {
				AssertScrubbed(t, err, cfg.SecretValues...)
			} else {
				assertTextScrubbed(t, b.Markdown, cfg.SecretValues...)
			}
		}
		setStatus(0)
	})
	if cfg.NewMissingSecret != nil {
		t.Run("missing-secret-health", func(t *testing.T) {
			err := cfg.NewMissingSecret(t, srv).Health(ctx)
			AssertScrubbed(t, err, cfg.SecretValues...)
			if !errors.Is(err, model.ErrSecretNotFound) {
				t.Fatalf("Health(missing secret) err = %v, want ErrSecretNotFound", err)
			}
		})
	}
}

// AssertScrubbed verifies err is non-nil and leaks no secrets, PEM headers, or token prefixes.
func AssertScrubbed(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected non-nil error")
	}
	assertTextScrubbed(t, err.Error(), secrets...)
}

func assertTextScrubbed(t *testing.T, msg string, secrets ...string) {
	t.Helper()
	if strings.Contains(msg, "-----BEGIN "+"PRIVATE KEY-----") || strings.Contains(msg, "lin_"+"api_") || strings.Contains(msg, "lin_"+"oauth_") {
		t.Fatalf("output leaked sensitive marker: %s", msg)
	}
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(msg, sec) {
			t.Fatalf("output leaked secret: %s", msg)
		}
		for _, line := range strings.Split(strings.ReplaceAll(sec, "\r\n", "\n"), "\n") {
			if len(line) >= 16 && strings.Contains(msg, line) {
				t.Fatalf("output leaked secret fragment: %s", msg)
			}
		}
	}
}

func seedContractIssue(srv *FixtureServer, defaultRepo, id string, status int) string {
	key, repo, num := parseFixtureID(defaultRepo, id)
	srv.SetIssue(key, IssueFixture{
		Repo: repo, Number: num, Key: id, Title: "Issue " + id, State: "open",
		Body: "## Acceptance Criteria\n- [ ] Verify " + id, URL: "https://tracker.example.com/issue/" + id, Status: status,
	})
	return key
}

func parseFixtureID(defaultRepo, id string) (lookupKey, repo string, num int) {
	if strings.HasPrefix(id, "#") {
		n, _ := strconv.Atoi(id[1:])
		return fmt.Sprintf("%s#%d", defaultRepo, n), defaultRepo, n
	}
	if r, nStr, ok := strings.Cut(id, "#"); ok {
		n, _ := strconv.Atoi(nStr)
		return id, r, n
	}
	return id, "", 0
}
