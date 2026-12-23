package forgetest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

type jmap = map[string]any

// ContractConfig configures RunContract for a forge.Forge implementation.
type ContractConfig struct {
	Name                                             string
	NewAdapter                                       func(t *testing.T, srv *FixtureServer) forge.Forge
	SupportsCheckRun, SupportsSelfPRCommentFallback  bool
	ExpectedLogin, ExpectedAppSlug, ExpectedGitToken string
	ExpectIsApp                                      bool
	SecretValues                                     []string
	RotateSecret                                     func(t *testing.T, srv *FixtureServer) (string, string)
	SetFault, SetSubmitFault                         func(status int, headers map[string]string, body string)
	SetCIState                                       func(sha string, st model.CIState)
}

// FixtureServer simulates GitHub REST endpoints for forge contract tests.
type FixtureServer struct {
	URL                         string
	srv                         *httptest.Server
	reqs                        atomic.Int32
	mu                          sync.Mutex
	login, appSlug, token, etag string
	rl                          model.RateLimitInfo
	ci                          map[string]model.CIState
	lists                       map[string][]jmap
	baseMerges                  map[string]bool
	fault, submitFault          faultCfg
}

type faultCfg struct {
	status  int
	headers map[string]string
	body    string
}

// NewFixtureServer starts an httptest server pre-seeded for contract tests.
func NewFixtureServer(t *testing.T) *FixtureServer {
	t.Helper()
	t1 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	u := func(l string) jmap { return jmap{"login": l} }
	fs := &FixtureServer{
		login: "alice", appSlug: "review-app", token: "fake-git-tok", etag: `"etag-contract"`,
		rl: model.RateLimitInfo{CoreLimit: 5000, CoreRemaining: 4980, CoreResetAt: 1700001234},
		ci: map[string]model.CIState{"sha7": model.CISettled},
		lists: map[string][]jmap{
			"pulls": {
				{"number": 7, "title": "Contract PR", "body": "Closes #14", "user": u("dev"), "updated_at": t1, "labels": []jmap{{"name": "go"}}, "assignees": []jmap{u("alice")}, "head": jmap{"sha": "sha7", "ref": "feat/c"}, "base": jmap{"ref": "v2"}},
				{"number": 8, "title": "Second PR", "user": u("bob"), "updated_at": t1, "assignees": []jmap{u("bob")}, "head": jmap{"sha": "sha8", "ref": "feat/b"}, "base": jmap{"ref": "v2"}},
			},
			"pulls/7/reviews":   {{"id": 1, "user": u("alice"), "commit_id": "sha7", "state": "COMMENTED", "body": "r1", "submitted_at": t1}, {"id": 2, "user": u("bob"), "commit_id": "sha7", "state": "APPROVED", "body": "r2", "submitted_at": t1}},
			"pulls/7/comments":  {{"id": 11, "user": u("alice"), "path": "a.go", "body": "rc1", "created_at": t1}, {"id": 12, "user": u("bob"), "path": "b.go", "body": "rc2", "created_at": t1}},
			"issues/7/comments": {{"id": 21, "user": u("alice"), "body": "ic1", "created_at": t1}, {"id": 22, "user": u("bob"), "body": "ic2", "created_at": t1}},
		},
		baseMerges: map[string]bool{"old1...new-base": true, "v2...base2": true},
	}
	fs.srv = httptest.NewServer(http.HandlerFunc(fs.serve))
	fs.URL = fs.srv.URL
	t.Cleanup(fs.srv.Close)
	return fs
}

func (s *FixtureServer) Client() *http.Client { return s.srv.Client() }
func (s *FixtureServer) ResetRequests()       { s.reqs.Store(0) }
func (s *FixtureServer) RequestCount() int    { return int(s.reqs.Load()) }
func (s *FixtureServer) SetCIState(sha string, st model.CIState) {
	s.mu.Lock()
	s.ci[sha] = st
	s.mu.Unlock()
}
func (s *FixtureServer) SetFault(st int, h map[string]string, b string) {
	s.mu.Lock()
	s.fault = faultCfg{st, h, b}
	s.mu.Unlock()
}
func (s *FixtureServer) SetSubmitFault(st int, h map[string]string, b string) {
	s.mu.Lock()
	s.submitFault = faultCfg{st, h, b}
	s.mu.Unlock()
}
func (s *FixtureServer) SetAuth(login, slug, token string) {
	s.mu.Lock()
	s.login, s.appSlug, s.token = cmp.Or(login, s.login), cmp.Or(slug, s.appSlug), cmp.Or(token, s.token)
	s.mu.Unlock()
}

func (s *FixtureServer) serve(w http.ResponseWriter, r *http.Request) {
	s.reqs.Add(1)
	s.mu.Lock()
	f, sf, login, slug, tok, etag, rl := s.fault, s.submitFault, s.login, s.appSlug, s.token, s.etag, s.rl
	s.mu.Unlock()
	if f.status != 0 {
		writeFault(w, f)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	switch {
	case p == "/user":
		writeJSON(w, 200, jmap{"login": login})
		return
	case p == "/app":
		writeJSON(w, 200, jmap{"slug": slug})
		return
	case strings.HasPrefix(p, "/app/installations/") && strings.HasSuffix(p, "/access_tokens"):
		writeJSON(w, 201, jmap{"token": tok, "expires_at": "2099-01-01T00:00:00Z"})
		return
	}
	seg := strings.SplitN(strings.TrimPrefix(p, "/repos/"), "/", 3)
	if !strings.HasPrefix(p, "/repos/") || len(seg) < 2 {
		http.NotFound(w, r)
		return
	}
	sub := ""
	if len(seg) == 3 {
		sub = seg[2]
	}
	switch {
	case sub == "":
		writeJSON(w, 200, jmap{"ok": true})
	case sub == "check-runs" && r.Method == http.MethodPost:
		writeJSON(w, 201, jmap{"id": 1})
	case (strings.HasPrefix(sub, "pulls/comments/") || strings.HasPrefix(sub, "issues/comments/")) && strings.HasSuffix(sub, "/reactions") && r.Method == http.MethodPost:
		writeJSON(w, 201, jmap{"id": 1, "content": "eyes"})
	case strings.HasPrefix(sub, "git/commits/"):
		sha := strings.TrimPrefix(sub, "git/commits/")
		writeJSON(w, 200, jmap{"sha": sha, "tree": jmap{"sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}})
	case strings.HasPrefix(sub, "compare/"):
		spec := strings.TrimPrefix(sub, "compare/")
		if r.Header.Get("Accept") == "application/vnd.github.v3.diff" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n"))
			return
		}
		ok := s.baseMerges[spec]
		if strings.HasPrefix(spec, "v2...") {
			writeJSON(w, 200, jmap{"status": map[bool]string{false: "diverged", true: "identical"}[ok]})
			return
		}
		par := map[bool][]any{false: {jmap{"sha": "old1"}}, true: {jmap{"sha": "old1"}, jmap{"sha": "base2"}}}[ok]
		writeJSON(w, 200, jmap{"commits": []any{jmap{"parents": par}}})
	case sub == "actions/runs" || strings.HasPrefix(sub, "commits/"):
		sha, kind := r.URL.Query().Get("head_sha"), "runs"
		if cp := strings.Split(strings.TrimPrefix(sub, "commits/"), "/"); strings.HasPrefix(sub, "commits/") && len(cp) == 2 {
			sha, kind = cp[0], cp[1]
		}
		s.serveCI(w, sha, kind)
	case sub == "pulls/7/reviews" && r.Method == http.MethodPost:
		if sf.status != 0 {
			writeFault(w, sf)
			return
		}
		writeJSON(w, 200, jmap{"id": 99})
	case sub == "pulls/7":
		writeJSON(w, 200, s.lists["pulls"][0])
	case sub == "pulls", s.lists[sub] != nil:
		if sub == "pulls" {
			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(rl.CoreLimit))
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(rl.CoreRemaining))
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(rl.CoreResetAt, 10))
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
		}
		items := s.lists[sub]
		if len(items) > 1 && r.URL.Query().Get("page") != "2" {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=2>; rel="next"`, s.URL, p))
			items = items[:1]
		} else if len(items) > 1 {
			items = items[1:]
		}
		writeJSON(w, 200, items)
	default:
		http.NotFound(w, r)
	}
}

func (s *FixtureServer) serveCI(w http.ResponseWriter, sha, kind string) {
	s.mu.Lock()
	st := s.ci[sha]
	s.mu.Unlock()
	if st == model.CIUnknown || st == "" {
		writeJSON(w, 403, jmap{"message": "forbidden"})
		return
	}
	if kind == "status" {
		state := map[model.CIState]string{model.CISettled: "success", model.CIPending: "pending", model.CIFailed: "failure"}[st]
		writeJSON(w, 200, jmap{"state": state, "statuses": []any{jmap{"context": "ci", "state": state}}})
		return
	}
	key := map[bool]string{false: "check_runs", true: "workflow_runs"}[kind == "runs"]
	item := jmap{"name": "ci", "status": "completed", "conclusion": map[bool]string{false: "success", true: "failure"}[st == model.CIFailed]}
	if st == model.CIPending {
		item["status"], item["conclusion"] = "in_progress", ""
	}
	writeJSON(w, 200, jmap{key: []any{item}})
}

// RunContract verifies all forge.Forge contract requirements against cfg.
func RunContract(t *testing.T, cfg ContractConfig) {
	t.Helper()
	ctx, srv := context.Background(), NewFixtureServer(t)
	srv.SetAuth(cfg.ExpectedLogin, cfg.ExpectedAppSlug, cfg.ExpectedGitToken)
	fg := cfg.NewAdapter(t, srv)
	if cfg.SetFault == nil {
		cfg.SetFault = srv.SetFault
	}
	if cfg.SetSubmitFault == nil {
		cfg.SetSubmitFault = srv.SetSubmitFault
	}
	if cfg.SetCIState == nil {
		cfg.SetCIState = srv.SetCIState
	}
	sec := "tok-leak"
	if len(cfg.SecretValues) > 0 {
		sec = cfg.SecretValues[0]
	}

	id, err := fg.WhoAmI(ctx)
	tok, err2 := fg.GitToken(ctx)
	chk(t, err == nil && err2 == nil && id.Login == cfg.ExpectedLogin && id.AppSlug == cfg.ExpectedAppSlug && id.IsApp == cfg.ExpectIsApp && tok != "" && (cfg.ExpectedGitToken == "" || tok == cfg.ExpectedGitToken), "WhoAmI/GitToken=(%+v,%v,%q,%v)", id, err, tok, err2)
	if cfg.RotateSecret != nil {
		nl, nt := cfg.RotateSecret(t, srv)
		id2, err := fg.WhoAmI(ctx)
		tok2, err2 := fg.GitToken(ctx)
		chk(t, err == nil && err2 == nil && id2.Login == nl && tok2 == nt, "post-rotate=(%+v,%v,%q,%v)", id2, err, tok2, err2)
		srv.SetAuth(cfg.ExpectedLogin, cfg.ExpectedAppSlug, cfg.ExpectedGitToken)
		fg = cfg.NewAdapter(t, srv)
	}
	pr, err := fg.GetPR(ctx, "acme/api", 7)
	chk(t, err == nil && pr.Number == 7 && pr.Title == "Contract PR" && pr.HeadSHA == "sha7" && pr.Author == "dev" && len(pr.Labels) == 1, "GetPR=(%+v,%v)", pr, err)
	srv.ResetRequests()
	for _, bad := range []string{"acme/api?x=1", "acme/api#1", "acme/../x"} {
		_, err := fg.GetPR(ctx, bad, 7)
		chk(t, err != nil, "GetPR(%q) expected error", bad)
	}
	chk(t, srv.RequestCount() == 0, "malformed slug sent %d HTTP requests", srv.RequestCount())
	for _, st := range []model.CIState{model.CISettled, model.CIPending, model.CIFailed, model.CIUnknown} {
		cfg.SetCIState("sha-"+string(st), st)
		got, err := fg.GetCIStatus(ctx, "acme/api", "sha-"+string(st))
		chk(t, err == nil && got.State == st, "GetCIStatus(%s)=(%+v,%v)", st, got, err)
	}
	all, err := fg.ListOpenPRs(ctx, "acme/api", forge.ListOptions{}, "")
	fil, err2 := fg.ListOpenPRs(ctx, "acme/api", forge.ListOptions{Assignee: "alice"}, "")
	r304, err3 := fg.ListOpenPRs(ctx, "acme/api", forge.ListOptions{}, all.ETag)
	chk(t, err == nil && err2 == nil && err3 == nil && len(all.PRs) >= 2 && all.ETag != "" && all.RateLimit.CoreLimit == 5000 && len(fil.PRs) > 0 && len(fil.PRs) < len(all.PRs) && r304.NotModified, "ListOpenPRs failed")
	revs, err := fg.ListReviews(ctx, "acme/api", 7)
	rc, err2 := fg.ListReviewComments(ctx, "acme/api", 7)
	ic, err3 := fg.ListIssueComments(ctx, "acme/api", 7)
	chk(t, err == nil && err2 == nil && err3 == nil && len(revs) == 2 && revs[1].State == "APPROVED" && len(rc) == 2 && rc[0].Path == "a.go" && len(ic) == 2 && ic[1].Body == "ic2", "reviews/comments failed")
	chk(t, fg.AddCommentReaction(ctx, "acme/api", 11, "eyes", true) == nil, "AddCommentReaction(review) failed")
	chk(t, fg.AddCommentReaction(ctx, "acme/api", 21, "eyes", false) == nil, "AddCommentReaction(issue) failed")
	res, err := fg.SubmitReview(ctx, "acme/api", 7, forge.SubmitReviewRequest{CommitID: "sha7", Body: "ok", Verdict: model.Verdict{Kind: model.VerdictClean}, PRAuthor: "dev"})
	chk(t, err == nil && res.EventPosted == "APPROVE" && res.InlineCount == 0 && !res.FallbackUsed, "SubmitReview=(%+v,%v)", res, err)
	inlRes, err := fg.SubmitReview(ctx, "acme/api", 7, forge.SubmitReviewRequest{
		CommitID:     "sha7",
		Body:         "summary",
		FallbackBody: "full",
		Verdict:      model.Verdict{Kind: model.VerdictFindings, Findings: 1},
		PRAuthor:     "dev",
		Comments:     []model.InlineComment{{Path: "a.go", Line: 1, Side: "RIGHT", Body: "`a.go:1` issue."}},
	})
	chk(t, err == nil && inlRes.EventPosted == "REQUEST_CHANGES" && inlRes.InlineCount == 1 && !inlRes.FallbackUsed, "SubmitReview(inline)=(%+v,%v)", inlRes, err)
	if cfg.SupportsSelfPRCommentFallback {
		sr, err := fg.SubmitReview(ctx, "acme/api", 7, forge.SubmitReviewRequest{CommitID: "sha7", Body: "self", Verdict: model.Verdict{Kind: model.VerdictFindings}, PRAuthor: cfg.ExpectedLogin})
		chk(t, err == nil && sr.EventPosted == "COMMENT", "self-PR fallback=(%+v,%v)", sr, err)
	}
	for _, tc := range [][2]int{{502, 1}, {429, 1}, {422, 0}} {
		cfg.SetSubmitFault(tc[0], map[string]string{"Retry-After": "1"}, "err leak "+sec)
		_, err := fg.SubmitReview(ctx, "acme/api", 7, forge.SubmitReviewRequest{CommitID: "sha7", Body: "x"})
		var se *forge.SubmitError
		chk(t, errors.As(err, &se) && se.Retryable == (tc[1] == 1), "status %d err=%v", tc[0], err)
		AssertScrubbed(t, err, cfg.SecretValues...)
	}
	cfg.SetSubmitFault(0, nil, "")
	err = fg.PublishCheckRun(ctx, "acme/api", forge.CheckRunRequest{HeadSHA: "sha7", Name: "auto-review", Status: "completed", Conclusion: "success"})
	chk(t, (err == nil) == cfg.SupportsCheckRun, "PublishCheckRun err=%v SupportsCheckRun=%v", err, cfg.SupportsCheckRun)
	ok1, err := fg.OnlyBaseMergesSince(ctx, "acme/api", "v2", "old1", "new-base")
	ok2, err2 := fg.OnlyBaseMergesSince(ctx, "acme/api", "v2", "old1", "new-feat")
	chk(t, err == nil && err2 == nil && ok1 && !ok2, "OnlyBaseMergesSince=(%v,%v)(%v,%v)", ok1, err, ok2, err2)
	tree, err := fg.GetCommitTree(ctx, "acme/api", "sha7")
	diffText, err2 := fg.CompareDiff(ctx, "acme/api", "v2", "sha7")
	chk(t, err == nil && err2 == nil && len(tree) == 40 && strings.Contains(diffText, "diff --git"), "GetCommitTree/CompareDiff=(%q,%v)(%q,%v)", tree, err, diffText, err2)
	chk(t, fg.Health(ctx, "acme/api") == nil, "Health(2xx) failed")
	for _, code := range []int{401, 503} {
		cfg.SetFault(code, nil, "bad auth "+sec)
		err := fg.Health(ctx, "acme/api")
		chk(t, err != nil, "Health(%d) expected error", code)
		AssertScrubbed(t, err, cfg.SecretValues...)
	}
	cfg.SetFault(0, nil, "")
}

// AssertScrubbed fails t if err contains any non-empty secret value.
func AssertScrubbed(t *testing.T, err error, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		chk(t, err == nil || s == "" || !strings.Contains(err.Error(), s), "error %v leaked secret", err)
	}
}

func chk(t *testing.T, ok bool, f string, a ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(f, a...)
	}
}

func writeFault(w http.ResponseWriter, f faultCfg) {
	for k, v := range f.headers {
		w.Header().Set(k, v)
	}
	writeJSON(w, f.status, jmap{"message": f.body})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
