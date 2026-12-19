package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
)

func setupTickExecDirs(t *testing.T) (binDir, matRoot string) {
	t.Helper()
	var err error
	binDir, err = os.MkdirTemp("", "auto-review-tick-bin-*")
	if err != nil {
		t.Fatalf("mkdtemp binDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(binDir) })
	if err := os.Chmod(binDir, 0o755); err != nil {
		t.Fatalf("chmod binDir: %v", err)
	}

	matRoot, err = os.MkdirTemp("", "auto-review-tick-mat-*")
	if err != nil {
		t.Fatalf("mkdtemp matRoot: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(matRoot) })
	if err := os.Chmod(matRoot, 0o755); err != nil {
		t.Fatalf("chmod matRoot: %v", err)
	}

	if os.Geteuid() != 0 {
		if _, err := os.Stat("/.dockerenv"); err != nil {
			bwrapPath := filepath.Join(binDir, "bwrap")
			script := "#!/bin/sh\nwhile [ \"$#\" -gt 0 ]; do\n  if [ \"$1\" = \"--\" ]; then shift; break; fi\n  shift\ndone\nif [ \"${4:-}\" = \"bwrap-probe\" ]; then\n  exit 0\nfi\nexec \"$@\"\n"
			if err := os.WriteFile(bwrapPath, []byte(script), 0o755); err != nil {
				t.Fatalf("write fake bwrap: %v", err)
			}
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", matRoot)
	return binDir, matRoot
}

func writeMockClaude(t *testing.T, binDir, jsonOut string, exitCode int) {
	t.Helper()
	script := fmt.Sprintf("#!/bin/sh\nset -eu\ntest ! -d .git\ntest -f .auto-review-pr.md\ntest -f .auto-review-diff.patch\ncat <<'__AUTO_REVIEW_MOCK_EOF__'\n%s\n__AUTO_REVIEW_MOCK_EOF__\nexit %d\n", jsonOut, exitCode)
	p := filepath.Join(binDir, "claude")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock claude: %v", err)
	}
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatalf("chmod mock claude: %v", err)
	}
}

func assertTickCleanDirs(t *testing.T, repoDir, matRoot string) {
	t.Helper()
	if entries, err := os.ReadDir(filepath.Join(repoDir, ".git", "worktrees")); err == nil && len(entries) != 0 {
		t.Fatalf("worktrees left behind after tick: %v", entries)
	}
	if entries, err := os.ReadDir(matRoot); err == nil && len(entries) != 0 {
		t.Fatalf("material dirs left behind after tick: %v", entries)
	}
}

func TestRunTickLiveAppCheckRunAndCleanup(t *testing.T) {
	tmpRoot := t.TempDir()
	cloneRoot := filepath.Join(tmpRoot, "clones")
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)
	headSHA, repoDir := setupDryTickRepoFixture(t, cloneRoot)
	binDir, matRoot := setupTickExecDirs(t)

	pemPath := filepath.Join(tmpRoot, "app.pem")
	key, pemText := writeAppPEMKey(t, pemPath)
	instTok := "inst-tok-" + strings.Repeat("TickLive91", 3)
	oauthTok := "claude-tick-oauth-" + strings.Repeat("Q7", 8)
	t.Setenv("AUTO_REVIEW_TICK_RUN_CLAUDE", oauthTok)

	type reviewPost struct {
		CommitID string `json:"commit_id"`
		Body     string `json:"body"`
		Event    string `json:"event"`
	}
	type checkPost struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	}

	var mu sync.Mutex
	var lastJWT string
	var postedReviews []reviewPost
	var postedChecks []checkPost
	var failSubmit atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			jwtStr := verifyCLIAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42)
			mu.Lock()
			lastJWT = jwtStr
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":42,"slug":"live-app"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
			jwtStr := verifyCLIAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42)
			mu.Lock()
			lastJWT = jwtStr
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      instTok,
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		default:
			if r.Header.Get("Authorization") != "Bearer "+instTok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprintf(w, `{"message":"unauthorized %s"}`, instTok)
				return
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls/7":
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"number":7,"title":"Live tick PR","body":"Closes #14","draft":false,
					"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev","type":"User"},
					"head":{"sha":%q,"ref":"feat/tick-live"},"base":{"ref":"v2"},"labels":[],"assignees":[]
				}`, headSHA)))
			case r.URL.Path == "/repos/acme/api/pulls/7/reviews" && r.Method == http.MethodGet:
				_, _ = w.Write([]byte(`[]`))
			case r.URL.Path == "/repos/acme/api/pulls/7/reviews" && r.Method == http.MethodPost:
				if failSubmit.Load() {
					w.WriteHeader(http.StatusInternalServerError)
					_ = json.NewEncoder(w).Encode(map[string]string{"message": "submit boom " + instTok + " " + pemText})
					return
				}
				var rp reviewPost
				if err := json.NewDecoder(r.Body).Decode(&rp); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				postedReviews = append(postedReviews, rp)
				mu.Unlock()
				_, _ = w.Write([]byte(`{"id":201,"state":"SUBMITTED"}`))
			case r.URL.Path == "/repos/acme/api/check-runs" && r.Method == http.MethodPost:
				var cp checkPost
				if err := json.NewDecoder(r.Body).Decode(&cp); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				postedChecks = append(postedChecks, cp)
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":301,"status":"completed"}`))
			case r.URL.Path == "/repos/acme/api/pulls/7/comments", r.URL.Path == "/repos/acme/api/issues/7/comments":
				_, _ = w.Write([]byte(`[]`))
			case r.URL.Path == "/repos/acme/api/actions/runs":
				_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
			case r.URL.Path == "/repos/acme/api/commits/"+headSHA+"/check-runs":
				_, _ = w.Write([]byte(`{"check_runs":[]}`))
			case r.URL.Path == "/repos/acme/api/commits/"+headSHA+"/status":
				_, _ = w.Write([]byte(`{"state":"success","statuses":[]}`))
			case r.URL.Path == "/graphql":
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), "closingIssuesReferences") {
					_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[]}}}}}`))
					return
				}
				_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"live-app[bot]"}}}`))
			case r.URL.Path == "/repos/acme/api/issues/14":
				_, _ = w.Write([]byte(`{"number":14,"title":"v2 rewrite","body":"Deliver M7b.","state":"open","html_url":"https://github.com/acme/api/issues/14"}`))
			default:
				http.NotFound(w, r)
			}
		}
	}))
	defer srv.Close()

	rtDir := filepath.Join(tmpRoot, "rt")
	cfgPath := filepath.Join(tmpRoot, "config.yaml")
	cfgYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      claude-oauth: AUTO_REVIEW_TICK_RUN_CLAUDE
    files:
      app-key: %q
auth:
  app:
    kind: github-app
    app_id: 42
    installation_id: 84
    private_key_secret: app-key
    base_url: %q
  claude:
    kind: claude-code
    token_secret: claude-oauth
defaults:
  forge: github
  forge_auth: app
  tracker: github-issues
  harness: claude-code
  harness_auth: claude
  model: sonnet
  small_model: haiku
  small_under: 500
  timeout: 600s
  publish_check_run: true
  check_run_name: auto-review
repos:
  - repo: acme/api
`, rtDir, pemPath, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cleanEnvelope := `{"type":"result","subtype":"success","is_error":false,"result":"Thinking...\nAUTO-REVIEW-BEGIN\n**No findings.** — looks good.\n\n<details><summary>Read: 1 closely</summary>\n\n| how | files |\n|---|---|\n| closely | ` + "`app.go`" + ` |\n</details>\n","total_cost_usd":0.02,"usage":{"output_tokens":33}}`
	writeMockClaude(t, binDir, cleanEnvelope, 0)

	// 1. JSON mode live tick.
	var stdout, stderr bytes.Buffer
	code := cli.RunTick([]string{"acme/api", "--pr", "7", "--config", cfgPath, "--vps-secrets", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("RunTick live --json code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	var payload struct {
		OK             bool   `json:"ok"`
		Repo           string `json:"repo"`
		PR             int    `json:"pr"`
		DryRun         bool   `json:"dry_run"`
		HeadSHA        string `json:"head_sha"`
		Model          string `json:"model"`
		Verdict        string `json:"verdict"`
		Findings       int    `json:"findings"`
		EventPosted    string `json:"event_posted"`
		CheckRunPosted bool   `json:"check_run_posted"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("invalid live tick JSON %q: %v", stdout.String(), err)
	}
	if !payload.OK || payload.Repo != "acme/api" || payload.PR != 7 || payload.DryRun ||
		payload.HeadSHA != headSHA || payload.Model != "haiku" || payload.Verdict != "clean" ||
		payload.Findings != 0 || payload.EventPosted != "APPROVE" || !payload.CheckRunPosted {
		t.Fatalf("unexpected live tick payload: %+v", payload)
	}

	mu.Lock()
	capturedJWT := lastJWT
	if len(postedReviews) != 1 || len(postedChecks) != 1 {
		mu.Unlock()
		t.Fatalf("postedReviews=%d postedChecks=%d, want 1/1", len(postedReviews), len(postedChecks))
	}
	rev := postedReviews[0]
	chk := postedChecks[0]
	mu.Unlock()

	if rev.CommitID != headSHA || rev.Event != "APPROVE" || !strings.Contains(rev.Body, "_Automated review._ • Commit: "+headSHA[:7]) {
		t.Fatalf("unexpected posted review: %+v", rev)
	}
	if mark, err := prompt.ParseMachineMark(rev.Body); err != nil || mark.Verdict != "clean" || mark.SHA != headSHA {
		t.Fatalf("unexpected MachineMark in posted review: %+v (err=%v)", mark, err)
	}
	if chk.HeadSHA != headSHA || chk.Status != "completed" || chk.Conclusion != "success" || chk.Name != "auto-review" {
		t.Fatalf("unexpected posted check run: %+v", chk)
	}
	assertNoTickLeak(t, stdout.String()+stderr.String(), headSHA, []string{tmpRoot, cloneRoot, matRoot, binDir}, pemText, instTok, oauthTok, capturedJWT)
	assertTickCleanDirs(t, repoDir, matRoot)

	// 2. Text mode live tick.
	stdout.Reset()
	stderr.Reset()
	if code := cli.RunTick([]string{"acme/api", "--pr", "7", "--config", cfgPath, "--vps-secrets"}, &stdout, &stderr); code != 0 {
		t.Fatalf("RunTick live text code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "acme/api") || !strings.Contains(stdout.String(), "clean") {
		t.Fatalf("unexpected live text output: %q", stdout.String())
	}
	assertTickCleanDirs(t, repoDir, matRoot)

	// 3. Compiled binary wiring check for live `auto-review tick`.
	binPath := filepath.Join(tmpRoot, "auto-review")
	if out, err := exec.Command("go", "build", "-o", binPath, "../../cmd/auto-review").CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/auto-review failed: %v\n%s", err, out)
	}
	cliOut, err := exec.Command(binPath, "tick", "acme/api", "--pr", "7", "--config", cfgPath, "--vps-secrets", "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("auto-review tick live failed: %v\n%s", err, cliOut)
	}
	if ok, _ := decodeJSONObject(t, string(cliOut))["ok"].(bool); !ok {
		t.Fatalf("binary live tick expected ok=true, got %q", cliOut)
	}
	assertTickCleanDirs(t, repoDir, matRoot)

	// 4. Upstream SubmitReview 500 scrubs secrets and cleans up worktree/material dir.
	failSubmit.Store(true)
	stdout.Reset()
	stderr.Reset()
	code = cli.RunTick([]string{"acme/api", "--pr", "7", "--config", cfgPath, "--vps-secrets", "--json"}, &stdout, &stderr)
	assertJSONErrorEnvelope(t, code, stdout.String())
	assertNoTickLeak(t, stdout.String()+stderr.String(), headSHA, []string{tmpRoot, cloneRoot, matRoot, binDir}, pemText, instTok, oauthTok, capturedJWT)
	assertTickCleanDirs(t, repoDir, matRoot)
	failSubmit.Store(false)

	// 5. Harness 401 auth fault latches fault file, skips SubmitReview, scrubs secrets, and cleans up.
	mu.Lock()
	beforeSubmits := len(postedReviews)
	mu.Unlock()
	faultEnvelope := fmt.Sprintf(`{"type":"result","subtype":"error","is_error":true,"api_error_status":401,"result":"unauthorized %s"}`, oauthTok)
	writeMockClaude(t, binDir, faultEnvelope, 1)

	stdout.Reset()
	stderr.Reset()
	code = cli.RunTick([]string{"acme/api", "--pr", "7", "--config", cfgPath, "--vps-secrets", "--json"}, &stdout, &stderr)
	assertJSONErrorEnvelope(t, code, stdout.String())
	assertNoTickLeak(t, stdout.String()+stderr.String(), headSHA, []string{tmpRoot, cloneRoot, matRoot, binDir}, pemText, instTok, oauthTok, capturedJWT)
	assertTickCleanDirs(t, repoDir, matRoot)

	mu.Lock()
	afterSubmits := len(postedReviews)
	mu.Unlock()
	if afterSubmits != beforeSubmits {
		t.Fatalf("auth fault must not submit review (before=%d after=%d)", beforeSubmits, afterSubmits)
	}
	fault, ok, fErr := harness.ReadFault(rtDir, "claude-code")
	if fErr != nil || !ok || fault.Model != "haiku" || strings.Contains(fault.Reason, oauthTok) {
		t.Fatalf("unexpected fault record: ok=%v err=%v fault=%+v", ok, fErr, fault)
	}
}
