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
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
)

func TestRunTickStandaloneWithoutPRAndStatus(t *testing.T) {
	tmpRoot := t.TempDir()
	cloneRoot := filepath.Join(tmpRoot, "clones")
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)
	headSHA, repoDir := setupDryTickRepoFixture(t, cloneRoot)
	binDir, matRoot := setupTickExecDirs(t)

	pemPath := filepath.Join(tmpRoot, "app.pem")
	key, pemText := writeAppPEMKey(t, pemPath)
	instTok := "inst-tok-" + strings.Repeat("SchedM8a1", 3)
	oauthTok := "claude-sched-oauth-" + strings.Repeat("M8", 7)
	t.Setenv("AUTO_REVIEW_M8A_CLAUDE", oauthTok)

	var mu sync.Mutex
	var lastJWT string
	var postedReviews int
	var reviewed atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			jwtStr := verifyCLIAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42)
			mu.Lock()
			lastJWT = jwtStr
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":42,"slug":"sched-app"}`))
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
				return
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls":
				w.Header().Set("ETag", `"sched-etag-1"`)
				w.Header().Set("X-RateLimit-Limit", "5000")
				w.Header().Set("X-RateLimit-Remaining", "4990")
				w.Header().Set("X-RateLimit-Reset", "1700001234")
				_, _ = w.Write([]byte(fmt.Sprintf(`[{
					"number":7,"title":"Standalone tick PR","body":"Closes #14","draft":false,
					"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev","type":"User"},
					"head":{"sha":%q,"ref":"feat/m8a"},"base":{"ref":"v2"},"labels":[],"assignees":[]
				}]`, headSHA)))
			case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls/7":
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"number":7,"title":"Standalone tick PR","body":"Closes #14","draft":false,
					"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev","type":"User"},
					"head":{"sha":%q,"ref":"feat/m8a"},"base":{"ref":"v2"},"labels":[],"assignees":[]
				}`, headSHA)))
			case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls/7/reviews":
				if reviewed.Load() {
					body, _ := prompt.FormatReviewWithMark("ok", headSHA, model.Verdict{Kind: model.VerdictClean}, 1700000000)
					_ = json.NewEncoder(w).Encode([]map[string]any{{
						"id": 201, "user": map[string]string{"login": "sched-app[bot]"},
						"commit_id": headSHA, "state": "APPROVED", "body": body,
						"submitted_at": "2026-03-01T12:05:00Z",
					}})
					return
				}
				_, _ = w.Write([]byte(`[]`))
			case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/pulls/7/reviews":
				reviewed.Store(true)
				mu.Lock()
				postedReviews++
				mu.Unlock()
				_, _ = w.Write([]byte(`{"id":201,"state":"SUBMITTED"}`))
			case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/check-runs":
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
				_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"sched-app[bot]"}}}`))
			case r.URL.Path == "/repos/acme/api/issues/14":
				_, _ = w.Write([]byte(`{"number":14,"title":"v2 rewrite","body":"Deliver M8a.","state":"open","html_url":"https://github.com/acme/api/issues/14"}`))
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
      claude-oauth: AUTO_REVIEW_M8A_CLAUDE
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
repos:
  - repo: acme/api
`, rtDir, pemPath, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cleanEnv := `{"type":"result","subtype":"success","is_error":false,"result":"AUTO-REVIEW-BEGIN\n**No findings.**\n","total_cost_usd":0.01,"usage":{"output_tokens":12}}`
	writeMockClaude(t, binDir, cleanEnv, 0)

	// 1. Standalone tick without --pr succeeds in --json and text modes.
	var stdout, stderr bytes.Buffer
	if code := cli.RunTick([]string{"--config", cfgPath, "--vps-secrets", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("standalone RunTick --json code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if ok, _ := decodeJSONObject(t, stdout.String())["ok"].(bool); !ok {
		t.Fatalf("expected ok=true in tick --json, got %q", stdout.String())
	}
	mu.Lock()
	capturedJWT := lastJWT
	reviewsCount := postedReviews
	mu.Unlock()
	if reviewsCount != 1 {
		t.Fatalf("expected 1 posted review from standalone tick, got %d", reviewsCount)
	}
	assertNoTickLeak(t, stdout.String()+stderr.String(), headSHA, []string{tmpRoot, cloneRoot, matRoot, binDir}, pemText, instTok, oauthTok, capturedJWT)
	assertTickCleanDirs(t, repoDir, matRoot)

	if _, err := os.Stat(filepath.Join(rtDir, "status.json")); err != nil {
		t.Fatalf("expected status.json written by standalone tick: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rtDir, "cursor")); err != nil {
		t.Fatalf("expected cursor written by standalone tick: %v", err)
	}

	// 2. cli.RunStatus reads status.json and reports stopped + recent_results + rate_limit.
	var stOut, stErr bytes.Buffer
	if code := cli.RunStatus([]string{"--config", cfgPath, "--vps-secrets", "--json"}, &stOut, &stErr); code != 0 {
		t.Fatalf("RunStatus --json code=%d out=%q err=%q", code, stOut.String(), stErr.String())
	}
	var stPayload struct {
		OK bool `json:"ok"`
		model.StatusSnapshot
	}
	if err := json.Unmarshal(stOut.Bytes(), &stPayload); err != nil {
		t.Fatalf("decode status JSON %q: %v", stOut.String(), err)
	}
	if !stPayload.OK || stPayload.Phase != "stopped" || len(stPayload.Active) != 0 ||
		stPayload.RateLimit == nil || stPayload.RateLimit.CoreRemaining != 4990 ||
		stPayload.RecentResults["acme/api#7"].Result != "clean" {
		t.Fatalf("unexpected RunStatus payload: %+v", stPayload)
	}

	// Text mode standalone tick (PR already reviewed -> 0 new reviews posted).
	stdout.Reset()
	stderr.Reset()
	if code := cli.RunTick([]string{"--config", cfgPath, "--vps-secrets"}, &stdout, &stderr); code != 0 {
		t.Fatalf("standalone RunTick text code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if strings.TrimSpace(stdout.String()) == "" {
		t.Fatal("expected non-empty text output from standalone RunTick")
	}

	// 3. Standalone tick respects daemon.lock exclusivity.
	lock, err := scheduler.AcquireDaemonLock(rtDir)
	if err != nil {
		t.Fatalf("AcquireDaemonLock: %v", err)
	}
	var lockOut, lockErr bytes.Buffer
	code := cli.RunTick([]string{"--config", cfgPath, "--vps-secrets", "--json"}, &lockOut, &lockErr)
	assertJSONErrorEnvelope(t, code, lockOut.String())
	_ = lock.Close()

	// 4. Compiled binary wiring for standalone `tick` and `status`.
	binPath := filepath.Join(tmpRoot, "auto-review")
	if out, err := exec.Command("go", "build", "-o", binPath, "../../cmd/auto-review").CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/auto-review failed: %v\n%s", err, out)
	}
	tickBinOut, err := exec.Command(binPath, "tick", "--config", cfgPath, "--vps-secrets", "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("binary tick failed: %v\n%s", err, tickBinOut)
	}
	if ok, _ := decodeJSONObject(t, string(tickBinOut))["ok"].(bool); !ok {
		t.Fatalf("binary tick expected ok=true, got %q", tickBinOut)
	}
	statusBinOut, err := exec.Command(binPath, "status", "--config", cfgPath, "--vps-secrets", "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("binary status failed: %v\n%s", err, statusBinOut)
	}
	if ok, _ := decodeJSONObject(t, string(statusBinOut))["ok"].(bool); !ok {
		t.Fatalf("binary status expected ok=true, got %q", statusBinOut)
	}
}

func TestRunStatusLivenessAndSecretScrubbing(t *testing.T) {
	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")
	cfgPath := filepath.Join(dir, "config.yaml")

	pat := "gh" + "p_" + strings.Repeat("StatLeak9", 4)
	sk := "sk-" + "ant-" + strings.Repeat("StatusKey8", 3)
	t.Setenv("AUTO_REVIEW_STATUS_PAT", pat)

	cfgYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      gh-pat: AUTO_REVIEW_STATUS_PAT
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
defaults:
  forge: github
  forge_auth: pat
repos:
  - repo: acme/api
`, rtDir)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Missing status.json reports phase=stopped cleanly.
	var out, errBuf bytes.Buffer
	if code := cli.RunStatus([]string{"--config", cfgPath, "--vps-secrets", "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("RunStatus(missing) code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if phase, _ := decodeJSONObject(t, out.String())["phase"].(string); phase != "stopped" {
		t.Fatalf("expected phase=stopped when status.json missing, got %q", out.String())
	}

	// Populate status.json with stale active review and secret strings in error reasons.
	rawSnap := model.StatusSnapshot{
		Phase:  "running",
		Active: []model.ActiveReview{{Repo: "acme/api", PR: 9, SHA: "deadbeef", Model: "sonnet"}},
		TickErrors: map[string]model.TickError{
			"acme/api": {ErrorKind: "auth", Reason: "failed with " + pat, At: "2026-03-01T12:00:00Z"},
		},
		RecentResults: map[string]model.RecentResult{
			"acme/api#9": {SHA: "deadbeef", Result: "error", Reason: "harness token " + sk, At: "2026-03-01T12:00:00Z"},
		},
	}
	data, _ := json.Marshal(rawSnap)
	if err := os.WriteFile(filepath.Join(rtDir, "status.json"), data, 0o600); err != nil {
		t.Fatalf("write status.json: %v", err)
	}

	// While daemon.lock is held, active item is kept and secrets are scrubbed.
	lock, err := scheduler.AcquireDaemonLock(rtDir)
	if err != nil {
		t.Fatalf("AcquireDaemonLock: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.RunStatus([]string{"--config", cfgPath, "--vps-secrets", "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("RunStatus(locked) code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	var locked struct {
		OK bool `json:"ok"`
		model.StatusSnapshot
	}
	if err := json.Unmarshal(out.Bytes(), &locked); err != nil {
		t.Fatalf("decode locked status: %v", err)
	}
	if !locked.OK || locked.Phase != "running" || len(locked.Active) != 1 || locked.Active[0].PR != 9 {
		t.Fatalf("unexpected locked status: %+v", locked)
	}
	assertNoTickLeak(t, out.String()+errBuf.String(), "", []string{dir}, pat, sk)
	_ = lock.Close()

	// When daemon.lock is not held, phase becomes "stopped", stale active items clear, and text/JSON scrub secrets.
	for _, args := range [][]string{
		{"--config", cfgPath, "--vps-secrets", "--json"},
		{"--config", cfgPath, "--vps-secrets"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := cli.RunStatus(args, &out, &errBuf); code != 0 {
			t.Fatalf("RunStatus(%v) code=%d out=%q err=%q", args, code, out.String(), errBuf.String())
		}
		assertNoTickLeak(t, out.String()+errBuf.String(), "", []string{dir}, pat, sk)
		if strings.Contains(strings.Join(args, " "), "--json") {
			var stopped struct {
				OK bool `json:"ok"`
				model.StatusSnapshot
			}
			if err := json.Unmarshal(out.Bytes(), &stopped); err != nil {
				t.Fatalf("decode stopped status: %v", err)
			}
			if !stopped.OK || stopped.Phase != "stopped" || len(stopped.Active) != 0 {
				t.Fatalf("unexpected stopped status: %+v", stopped)
			}
		} else if !strings.Contains(out.String(), "stopped") {
			t.Fatalf("expected 'stopped' in text status output, got %q", out.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := cli.RunStatus([]string{"--help"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "status") {
		t.Fatalf("status --help failed: code=%d out=%q", code, out.String())
	}
	out.Reset()
	errBuf.Reset()
	code := cli.RunStatus([]string{"--bogus", "--json"}, &out, &errBuf)
	assertJSONErrorEnvelope(t, code, out.String())
}
