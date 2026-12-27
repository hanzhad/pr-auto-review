package review_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/diff"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker/githubissues"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initReviewBareFixture(t *testing.T) (bareDir, headSHA string) {
	t.Helper()
	seed := filepath.Join(t.TempDir(), "seed")
	runGit(t, "", "init", "-b", "v2", seed)
	runGit(t, seed, "config", "user.name", "Test Bot")
	runGit(t, seed, "config", "user.email", "bot@example.com")

	baseFiles := map[string]string{
		".gitattributes": "gen/*.ts linguist-generated\n",
		"src/app.go":     "package app\n\nfunc Hello() string { return \"v1\" }\n",
		"pkg/a_test.go":  "package pkg\n",
		"go.sum":         "example.com/dep v1.0.0 h1:aaa\n",
		"gen/out.ts":     "// base\n",
	}
	for rel, body := range baseFiles {
		full := filepath.Join(seed, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runGit(t, seed, "add", ".")
	runGit(t, seed, "commit", "-m", "base commit")

	bareDir = filepath.Join(t.TempDir(), "origin.git")
	runGit(t, "", "clone", "--bare", seed, bareDir)

	prDir := filepath.Join(t.TempDir(), "pr-branch")
	runGit(t, "", "clone", bareDir, prDir)
	runGit(t, prDir, "config", "user.name", "PR Author")
	runGit(t, prDir, "config", "user.email", "author@example.org")
	runGit(t, prDir, "checkout", "-b", "feat/m7a-prep")

	updates := map[string]string{
		"src/app.go":    "package app\n\nfunc Hello() string { return \"v2\" }\n",
		"pkg/a_test.go": "package pkg\n\nimport \"testing\"\n\nfunc TestOK(t *testing.T) {}\n",
		"go.sum":        "example.com/dep v1.1.0 h1:bbb\n",
		"gen/out.ts":    "// regenerated\n",
	}
	for rel, body := range updates {
		if err := os.WriteFile(filepath.Join(prDir, rel), []byte(body), 0o644); err != nil {
			t.Fatalf("write pr %s: %v", rel, err)
		}
	}
	runGit(t, prDir, "add", ".")
	runGit(t, prDir, "commit", "-m", "implement review prep")
	headSHA = runGit(t, prDir, "rev-parse", "HEAD")
	runGit(t, prDir, "push", "origin", "HEAD:refs/pull/7/head")
	return bareDir, headSHA
}

func newReviewMockServer(t *testing.T, tok, headSHA string, withHistory *atomic.Bool, failIssueComments *atomic.Bool) *httptest.Server {
	t.Helper()
	autoBody := prompt.FormatReview("**No findings.** — prior commit ok.", "0000000000000000000000000000000000000000")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"reviewer-bot","type":"User"}`))
		case "/repos/acme/api/pulls/7":
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"number":7,"title":"Review prep PR","body":"Closes #12","draft":false,
				"updated_at":"2026-03-01T12:00:00Z",
				"user":{"login":"pr-author","type":"User"},
				"head":{"sha":%q,"ref":"feat/m7a-prep"},"base":{"ref":"v2"},
				"labels":[],"assignees":[]
			}`, headSHA)))
		case "/repos/acme/api/pulls/7/reviews":
			if !withHistory.Load() {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":1,"user":{"login":"reviewer-bot"},"commit_id":"0000000","state":"APPROVED","body":%q,"submitted_at":"2026-03-01T10:00:00Z"}]`, autoBody)))
		case "/repos/acme/api/pulls/7/comments":
			if !withHistory.Load() {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(`[{"id":2,"user":{"login":"alice"},"path":"src/app.go","line":42,"in_reply_to_id":1,"author_association":"OWNER","body":"inline note","created_at":"2026-03-01T10:30:00Z"}]`))
		case "/repos/acme/api/issues/7/comments":
			if failIssueComments.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprintf(w, `{"message":"comments failure %s"}`, tok)
				return
			}
			if !withHistory.Load() {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(`[{"id":3,"user":{"login":"pr-author"},"body":"addressed","created_at":"2026-03-01T11:00:00Z"}]`))
		case "/repos/acme/api/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[{"name":"CI","status":"completed","conclusion":"success"}]}`))
		case "/repos/acme/api/commits/" + headSHA + "/check-runs":
			_, _ = w.Write([]byte(`{"check_runs":[]}`))
		case "/repos/acme/api/commits/" + headSHA + "/status":
			_, _ = w.Write([]byte(`{"state":"success","statuses":[]}`))
		case "/graphql":
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "closingIssuesReferences") {
				_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[]}}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"reviewer-bot"}}}`))
		case "/repos/acme/api/issues/12":
			_, _ = w.Write([]byte(`{"number":12,"title":"Review prep issue","body":"Deliver M7a review preparation.","state":"open","html_url":"https://github.com/acme/api/issues/12"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPrepareEndToEndAndCleanup(t *testing.T) {
	bareDir, headSHA := initReviewBareFixture(t)
	tok := "gh" + "p_" + strings.Repeat("PrepTest88", 4)
	var withHistory, failComments atomic.Bool
	withHistory.Store(true)
	srv := newReviewMockServer(t, tok, headSHA, &withHistory, &failComments)

	st := secret.NewMemoryStore()
	if err := st.Set(context.Background(), "gh-pat", []byte(tok)); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	prof := model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}
	fg, err := github.New(prof, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	tr, err := githubissues.New(prof, st, srv.Client())
	if err != nil {
		t.Fatalf("githubissues.New: %v", err)
	}

	cloneRoot := filepath.Join(t.TempDir(), "clones")
	cfg := model.Config{
		Version: 2,
		Defaults: model.DefaultsConfig{
			Model:         "sonnet",
			SmallModel:    "haiku",
			SmallUnder:    500,
			PlanOver:      1500,
			PlanOverFiles: 40,
			ReadBudget:    150000,
			Timeout:       "600s",
		},
	}

	prep, err := review.Prepare(context.Background(), review.PrepareRequest{
		Repo:      "acme/api",
		PR:        7,
		CloneRoot: cloneRoot,
		RemoteURL: bareDir,
		Config:    cfg,
		Forge:     fg,
		Tracker:   tr,
	})
	if err != nil {
		t.Fatalf("review.Prepare: %v", err)
	}
	if prep.Cleanup == nil {
		t.Fatal("PreparedReview.Cleanup is nil")
	}

	if prep.PR.HeadSHA != headSHA || prep.Model != "haiku" || prep.Timeout != 600*time.Second {
		t.Fatalf("unexpected PreparedReview summary: sha=%s model=%s timeout=%v", prep.PR.HeadSHA, prep.Model, prep.Timeout)
	}
	if prep.ReadingPlan || prep.OverBudget || prep.Briefing.Fetched != 1 {
		t.Fatalf("unexpected plan/budget/briefing: plan=%v over=%v fetched=%d", prep.ReadingPlan, prep.OverBudget, prep.Briefing.Fetched)
	}
	if got := runGit(t, prep.WorktreeDir, "rev-parse", "HEAD"); got != headSHA {
		t.Fatalf("worktree HEAD = %q, want %q", got, headSHA)
	}
	if !strings.Contains(prep.DiffPatch, "src/app.go") || strings.Contains(prep.DiffPatch, "go.sum") || strings.Contains(prep.DiffPatch, "gen/out.ts") {
		t.Fatalf("DiffPatch generated stripping failed:\n%s", prep.DiffPatch)
	}
	if len(prep.DroppedGenerated) != 2 {
		t.Fatalf("DroppedGenerated = %+v, want 2 entries", prep.DroppedGenerated)
	}
	kinds := map[string]diff.FileKind{}
	for _, f := range prep.Files {
		kinds[f.Path] = f.Kind
	}
	if kinds["src/app.go"] != diff.KindSource || kinds["pkg/a_test.go"] != diff.KindTests ||
		kinds["go.sum"] != diff.KindGenerated || kinds["gen/out.ts"] != diff.KindGenerated {
		t.Fatalf("unexpected classified file kinds: %+v", kinds)
	}
	for _, want := range []string{"#12", "Review prep issue", "## files in the patch", "## left out of the patch", "src/app.go"} {
		if !strings.Contains(prep.Metadata, want) {
			t.Fatalf("Metadata missing %q:\n%s", want, prep.Metadata)
		}
	}
	for _, want := range []string{"[AUTO-REVIEW]", "[HUMAN]", "inline note", "addressed"} {
		if !strings.Contains(prep.History, want) {
			t.Fatalf("History missing %q:\n%s", want, prep.History)
		}
	}
	if !strings.Contains(prep.Guidance, prompt.Sentinel) || !strings.Contains(prep.Guidance, ".auto-review-history.md") {
		t.Fatalf("Guidance missing sentinel or history section:\n%s", prep.Guidance)
	}
	if !strings.Contains(prep.Task, "#7") || !strings.Contains(prep.Task, ".auto-review-diff.patch") {
		t.Fatalf("Task missing PR or diff path:\n%s", prep.Task)
	}

	if err := prep.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(prep.WorktreeDir); !os.IsNotExist(err) {
		t.Fatalf("WorktreeDir still exists after Cleanup: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(prep.RepoDir, ".git", "worktrees")); err == nil && len(entries) != 0 {
		t.Fatalf("stale worktree metadata remains after Cleanup: %v", entries)
	}
	if err := prep.Cleanup(); err != nil {
		t.Fatalf("second Cleanup call failed: %v", err)
	}

	// Plan/budget escalation, primary model selection, and empty history behavior.
	withHistory.Store(false)
	smallUnder := 1
	cfg.Defaults.PlanOver = 5
	cfg.Defaults.ReadBudget = 10
	cfg.Repos = []model.RepoConfig{{Repo: "acme/api", Model: "opus", SmallModel: "haiku", SmallUnder: &smallUnder}}

	prepLarge, err := review.Prepare(context.Background(), review.PrepareRequest{
		Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir,
		Config: cfg, Forge: fg, Tracker: tr,
	})
	if err != nil {
		t.Fatalf("review.Prepare(large): %v", err)
	}
	defer func() { _ = prepLarge.Cleanup() }()
	if prepLarge.Model != "opus" || !prepLarge.ReadingPlan || !prepLarge.OverBudget || prepLarge.Timeout < 1200*time.Second {
		t.Fatalf("unexpected large/override prep: model=%s plan=%v over=%v timeout=%v",
			prepLarge.Model, prepLarge.ReadingPlan, prepLarge.OverBudget, prepLarge.Timeout)
	}
	if prepLarge.History != "" || strings.Contains(prepLarge.Guidance, ".auto-review-history.md") {
		t.Fatalf("expected empty history to omit history section, got history=%q", prepLarge.History)
	}
	if !strings.Contains(prepLarge.Guidance, "READING-PLAN-BEGIN") || !strings.Contains(prepLarge.Guidance, "over the read budget") {
		t.Fatalf("Guidance missing plan/budget sections:\n%s", prepLarge.Guidance)
	}
	if err := prepLarge.Cleanup(); err != nil {
		t.Fatalf("prepLarge.Cleanup: %v", err)
	}

	// History source failure must fail Prepare (never partial history), scrub secret, and remove worktree.
	failComments.Store(true)
	_, err = review.Prepare(context.Background(), review.PrepareRequest{
		Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir,
		Config: cfg, Forge: fg, Tracker: tr,
	})
	if err == nil {
		t.Fatal("expected Prepare error when issue comments endpoint fails")
	}
	if strings.Contains(err.Error(), tok) {
		t.Fatalf("Prepare error leaked token: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(prep.RepoDir, ".git", "worktrees")); err == nil && len(entries) != 0 {
		t.Fatalf("Prepare leaked worktree on failure: %v", entries)
	}
}

func TestPrepareReReviewAndHistoryCommentMetadata(t *testing.T) {
	bareDir, headSHA := initReviewBareFixture(t)
	tok := "gh" + "p_" + strings.Repeat("ReRevPrep7", 4)
	var withHistory, failComments atomic.Bool
	withHistory.Store(true)
	srv := newReviewMockServer(t, tok, headSHA, &withHistory, &failComments)

	st := secret.NewMemoryStore()
	if err := st.Set(context.Background(), "gh-pat", []byte(tok)); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	prof := model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}
	fg, err := github.New(prof, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	tr, err := githubissues.New(prof, st, srv.Client())
	if err != nil {
		t.Fatalf("githubissues.New: %v", err)
	}

	cloneRoot := filepath.Join(t.TempDir(), "clones")
	cfg := model.Config{
		Version: 2,
		Defaults: model.DefaultsConfig{
			Model:         "sonnet",
			SmallModel:    "haiku",
			SmallUnder:    500,
			PlanOver:      1500,
			PlanOverFiles: 40,
			ReadBudget:    150000,
			Timeout:       "600s",
		},
	}

	prepNormal, err := review.Prepare(context.Background(), review.PrepareRequest{
		Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir,
		Config: cfg, Forge: fg, Tracker: tr,
	})
	if err != nil {
		t.Fatalf("review.Prepare(normal): %v", err)
	}
	defer func() { _ = prepNormal.Cleanup() }()

	// Inline review comment header must include #ID, :Line, and reply to #InReplyToID.
	for _, want := range []string{"#2", "src/app.go:42", "reply to #1"} {
		if !strings.Contains(prepNormal.History, want) {
			t.Fatalf("History missing %q:\n%s", want, prepNormal.History)
		}
	}

	prepReReview, err := review.Prepare(context.Background(), review.PrepareRequest{
		Repo: "acme/api", PR: 7, CloneRoot: cloneRoot, RemoteURL: bareDir,
		Config: cfg, Forge: fg, Tracker: tr, ReReview: true,
	})
	if err != nil {
		t.Fatalf("review.Prepare(ReReview=true): %v", err)
	}
	defer func() { _ = prepReReview.Cleanup() }()

	if prepReReview.Guidance == prepNormal.Guidance {
		t.Fatal("Prepare(ReReview=true) did not include dispute-verification guidance in Guidance")
	}
	added := strings.ToLower(strings.TrimPrefix(prepReReview.Guidance, prepNormal.Guidance))
	for _, want := range []string{"disput", "verify", "code"} {
		if !strings.Contains(added, want) {
			t.Fatalf("Prepare(ReReview=true) guidance missing %q:\n%s", want, added)
		}
	}
}

func TestPrepareGitHubAppAutoDiscovery(t *testing.T) {
	bareDir, headSHA := initReviewBareFixture(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey: %v", err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE " + "KEY", Bytes: der}))
	instTok := "inst-tok-" + strings.Repeat("PrepAuto1", 3)

	var instCalls, tokCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
			instCalls.Add(1)
			_, _ = w.Write([]byte(`[{"id":101,"account":{"login":"acme"}}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/101/access_tokens":
			tokCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":%q,"expires_at":%q}`, instTok, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		case r.Header.Get("Authorization") != "Bearer "+instTok:
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/repos/acme/api/pulls/7":
			_, _ = fmt.Fprintf(w, `{"number":7,"title":"App prep PR","body":"Closes #12","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"alice","type":"User"},"head":{"sha":%q,"ref":"feat/m7a-prep"},"base":{"ref":"v2"},"labels":[],"assignees":[]}`, headSHA)
		case r.URL.Path == "/repos/acme/api/pulls/7/reviews",
			r.URL.Path == "/repos/acme/api/pulls/7/comments",
			r.URL.Path == "/repos/acme/api/issues/7/comments":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/repos/acme/api/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
		case r.URL.Path == "/repos/acme/api/commits/"+headSHA+"/check-runs":
			_, _ = w.Write([]byte(`{"check_runs":[]}`))
		case r.URL.Path == "/repos/acme/api/commits/"+headSHA+"/status":
			_, _ = w.Write([]byte(`{"state":"success","statuses":[]}`))
		case r.URL.Path == "/graphql":
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[]}}}}}`))
		case r.URL.Path == "/repos/acme/api/issues/12":
			_, _ = w.Write([]byte(`{"number":12,"title":"Prep issue","body":"Auto discovery works.","state":"open"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := secret.NewMemoryStore()
	if err := st.Set(context.Background(), "app-key", []byte(pemText)); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	prof := model.AuthProfile{Kind: "github-app", AppID: 42, PrivateKeySecret: "app-key", BaseURL: srv.URL}
	fg, err := github.New(prof, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	tr, err := githubissues.New(prof, st, srv.Client())
	if err != nil {
		t.Fatalf("githubissues.New: %v", err)
	}

	prep, err := review.Prepare(context.Background(), review.PrepareRequest{
		Repo:      "acme/api",
		PR:        7,
		CloneRoot: filepath.Join(t.TempDir(), "clones"),
		RemoteURL: bareDir,
		Config:    model.Config{Version: 2},
		Forge:     fg,
		Tracker:   tr,
	})
	if err != nil {
		t.Fatalf("review.Prepare: %v", err)
	}
	defer func() { _ = prep.Cleanup() }()
	if prep.Briefing.Fetched != 1 || instCalls.Load() == 0 || tokCalls.Load() == 0 {
		t.Fatalf("unexpected Prepare auto-discovery result: fetched=%d instCalls=%d tokCalls=%d", prep.Briefing.Fetched, instCalls.Load(), tokCalls.Load())
	}
}

func TestPrepareWorktreeUnderCloneRoot(t *testing.T) {
	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	bareDir, headSHA := initReviewBareFixture(t)
	tok := "gh" + "p_" + strings.Repeat("WtRootTest", 4)
	var withHistory, failComments atomic.Bool
	srv := newReviewMockServer(t, tok, headSHA, &withHistory, &failComments)

	st := secret.NewMemoryStore()
	if err := st.Set(context.Background(), "gh-pat", []byte(tok)); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	prof := model.AuthProfile{Kind: "github-pat", TokenSecret: "gh-pat", BaseURL: srv.URL}
	fg, err := github.New(prof, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	tr, err := githubissues.New(prof, st, srv.Client())
	if err != nil {
		t.Fatalf("githubissues.New: %v", err)
	}

	cloneRoot := filepath.Join(t.TempDir(), "clones")
	prep, err := review.Prepare(context.Background(), review.PrepareRequest{
		Repo:      "acme/api",
		PR:        7,
		CloneRoot: cloneRoot,
		RemoteURL: bareDir,
		Config:    model.Config{Version: 2},
		Forge:     fg,
		Tracker:   tr,
	})
	if err != nil {
		t.Fatalf("review.Prepare: %v", err)
	}

	wtRoot := filepath.Join(cloneRoot, ".worktrees")
	relWT, err := filepath.Rel(wtRoot, prep.WorktreeDir)
	if err != nil || relWT == "." || relWT == ".." || strings.HasPrefix(relWT, ".."+string(os.PathSeparator)) {
		_ = prep.Cleanup()
		t.Fatalf("WorktreeDir %q is not under %q (rel=%q, err=%v)", prep.WorktreeDir, wtRoot, relWT, err)
	}
	wtParent := filepath.Dir(prep.WorktreeDir)
	if filepath.Base(prep.WorktreeDir) != "wt" || !strings.HasPrefix(filepath.Base(wtParent), "auto-review-wt-7-") || filepath.Clean(filepath.Dir(wtParent)) != filepath.Clean(wtRoot) {
		_ = prep.Cleanup()
		t.Fatalf("WorktreeDir %q does not match <cloneRoot>/.worktrees/auto-review-wt-7-*/wt", prep.WorktreeDir)
	}

	if relTmp, err := filepath.Rel(isolatedTmp, prep.WorktreeDir); err == nil && relTmp != ".." && !strings.HasPrefix(relTmp, ".."+string(os.PathSeparator)) {
		_ = prep.Cleanup()
		t.Fatalf("WorktreeDir %q must not be under TMPDIR %q", prep.WorktreeDir, isolatedTmp)
	}

	if err := prep.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(prep.WorktreeDir); !os.IsNotExist(err) {
		t.Fatalf("WorktreeDir still exists after Cleanup: %v", err)
	}
	if _, err := os.Stat(wtParent); !os.IsNotExist(err) {
		t.Fatalf("worktree parent %q still exists after Cleanup: %v", wtParent, err)
	}
	info, err := os.Lstat(wtRoot)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected worktree root %q preserved after Cleanup, info=%v err=%v", wtRoot, info, err)
	}
}
