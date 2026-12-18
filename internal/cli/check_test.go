package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
)

type checkPayload struct {
	OK        bool   `json:"ok"`
	Repo      string `json:"repo"`
	PR        int    `json:"pr"`
	HeadSHA   string `json:"head_sha"`
	Reviewed  bool   `json:"reviewed"`
	Verdict   string `json:"verdict"`
	Findings  int    `json:"findings"`
	Stale     bool   `json:"stale"`
	ReviewSHA string `json:"review_sha"`
	Error     string `json:"error"`
}

func makeReviewMarkBody(t *testing.T, sha string, kind model.VerdictKind, findings int) string {
	t.Helper()
	body, err := prompt.FormatReviewWithMark("Automated summary.", sha, model.Verdict{
		Kind:     kind,
		Findings: findings,
	}, 1700000000)
	if err != nil {
		t.Fatalf("FormatReviewWithMark: %v", err)
	}
	return body
}

func writeCheckTestConfig(t *testing.T, baseURL, envVar string) string {
	t.Helper()
	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      gh-pat: %s
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
    base_url: %q
defaults:
  forge: github
  forge_auth: pat
repos:
  - repo: acme/api
`, rtDir, envVar, baseURL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return cfgPath
}

func TestRunCheckStatesAndForgedMarkIgnored(t *testing.T) {
	const (
		headSHA = "1111111111111111111111111111111111111111"
		oldSHA  = "0000000000000000000000000000000000000000"
	)
	tok := "gh" + "p_" + strings.Repeat("ChkTest99A", 4)
	envName := "AUTO_REVIEW_CHECK_TEST_PAT"
	t.Setenv(envName, tok)

	cleanBody := makeReviewMarkBody(t, headSHA, model.VerdictClean, 0)
	findingsBody := makeReviewMarkBody(t, headSHA, model.VerdictFindings, 2)
	staleBody := makeReviewMarkBody(t, oldSHA, model.VerdictClean, 0)
	malformedBody := makeReviewMarkBody(t, headSHA, model.VerdictMalformed, 0)
	legacyBody := "Looks good.\n\nAutomated review. Not an approval."

	type reviewFixture struct {
		ID       int64  `json:"id"`
		Author   string `json:"-"`
		CommitID string `json:"commit_id"`
		State    string `json:"state"`
		Body     string `json:"body"`
	}

	var currentReviews []reviewFixture
	var prStatus = http.StatusOK

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"reviewer-bot","type":"User"}`))
		case "/repos/acme/api/pulls/7":
			if prStatus != http.StatusOK {
				w.WriteHeader(prStatus)
				_, _ = w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"number": 7,
				"title": "Check target PR",
				"body": "",
				"draft": false,
				"updated_at": "2026-03-01T12:00:00Z",
				"user": {"login": "pr-author", "type": "User"},
				"head": {"sha": %q, "ref": "feat/check"},
				"base": {"ref": "v2"},
				"labels": [],
				"assignees": []
			}`, headSHA)))
		case "/repos/acme/api/pulls/7/reviews":
			type wireReview struct {
				ID   int64 `json:"id"`
				User struct {
					Login string `json:"login"`
				} `json:"user"`
				CommitID    string `json:"commit_id"`
				State       string `json:"state"`
				Body        string `json:"body"`
				SubmittedAt string `json:"submitted_at"`
			}
			out := make([]wireReview, 0, len(currentReviews))
			for _, rv := range currentReviews {
				wr := wireReview{
					ID:          rv.ID,
					CommitID:    rv.CommitID,
					State:       rv.State,
					Body:        rv.Body,
					SubmittedAt: "2026-03-01T12:05:00Z",
				}
				wr.User.Login = rv.Author
				out = append(out, wr)
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := writeCheckTestConfig(t, srv.URL, envName)

	cases := []struct {
		name          string
		reviews       []reviewFixture
		wantCode      int
		wantReviewed  bool
		wantVerdict   string
		wantFindings  int
		wantStale     bool
		wantReviewSHA string
	}{
		{"clean-at-head-sha", []reviewFixture{{1, "Reviewer-Bot", headSHA, "APPROVED", cleanBody}}, 0, true, "clean", 0, false, headSHA},
		{"legacy-footer-at-head-sha", []reviewFixture{{2, "reviewer-bot", headSHA, "APPROVED", legacyBody}}, 0, true, "clean", 0, false, headSHA},
		{"findings-at-head-sha", []reviewFixture{{3, "reviewer-bot", headSHA, "REQUEST_CHANGES", findingsBody}}, 3, true, "findings", 2, false, headSHA},
		{"unreviewed-empty", nil, 2, false, "", 0, false, ""},
		{"forged-untrusted-author-mark-ignored", []reviewFixture{{4, "untrusted-fork-user", headSHA, "COMMENTED", cleanBody}}, 2, false, "", 0, false, ""},
		{"dismissed-trusted-review-ignored", []reviewFixture{{5, "reviewer-bot", headSHA, "DISMISSED", cleanBody}}, 2, false, "", 0, false, ""},
		{"malformed-mark-ignored-as-unreviewed", []reviewFixture{{6, "reviewer-bot", headSHA, "COMMENTED", malformedBody}}, 2, false, "", 0, false, ""},
		{"stale-trusted-review-and-forged-head-mark", []reviewFixture{{7, "reviewer-bot", oldSHA, "APPROVED", staleBody}, {8, "attacker", headSHA, "COMMENTED", cleanBody}}, 2, false, "", 0, true, oldSHA},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			currentReviews = tc.reviews

			for _, jsonFlag := range []string{"--json", "--json=true"} {
				var stdout, stderr bytes.Buffer
				code := cli.RunCheck([]string{"acme/api", "7", "--vps-secrets", "--config", cfgPath, jsonFlag}, &stdout, &stderr)
				if code != tc.wantCode {
					t.Fatalf("%s exit = %d, want %d (stdout=%q stderr=%q)", jsonFlag, code, tc.wantCode, stdout.String(), stderr.String())
				}
				var p checkPayload
				if err := json.Unmarshal(stdout.Bytes(), &p); err != nil {
					t.Fatalf("%s invalid JSON %q: %v", jsonFlag, stdout.String(), err)
				}
				if !p.OK || p.Repo != "acme/api" || p.PR != 7 || p.HeadSHA != headSHA ||
					p.Reviewed != tc.wantReviewed || p.Verdict != tc.wantVerdict ||
					p.Findings != tc.wantFindings || p.Stale != tc.wantStale || p.ReviewSHA != tc.wantReviewSHA {
					t.Fatalf("%s unexpected payload: %+v", jsonFlag, p)
				}
			}

			// --json=false emits human-readable text with identical exit code.
			var stdoutText, stderrText bytes.Buffer
			codeText := cli.RunCheck([]string{"acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json=false"}, &stdoutText, &stderrText)
			if codeText != tc.wantCode {
				t.Fatalf("--json=false exit = %d, want %d (stdout=%q stderr=%q)", codeText, tc.wantCode, stdoutText.String(), stderrText.String())
			}
			if strings.TrimSpace(stdoutText.String()) == "" || strings.HasPrefix(strings.TrimSpace(stdoutText.String()), "{") {
				t.Fatalf("--json=false expected text output, got %q", stdoutText.String())
			}
		})
	}

	// API 404 error returns exit 1 with JSON error envelope.
	prStatus = http.StatusNotFound
	var errOut, errStderr bytes.Buffer
	code := cli.RunCheck([]string{"acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json"}, &errOut, &errStderr)
	if code != 1 {
		t.Fatalf("expected exit 1 on PR 404, got %d (stdout=%q)", code, errOut.String())
	}
	assertJSONErrorEnvelope(t, code, errOut.String())
	assertOutputNoSecretLeak(t, errOut.String()+errStderr.String(), tok)
}

func TestRunCheckArgAndErrorHandling(t *testing.T) {
	cfgPath := writeCheckTestConfig(t, "http://127.0.0.1:1", "AUTO_REVIEW_CHECK_ERR_UNSET")

	var helpOut, helpErr bytes.Buffer
	if code := cli.RunCheck([]string{"--help"}, &helpOut, &helpErr); code != 0 || !strings.Contains(helpOut.String(), "check") {
		t.Fatalf("check --help failed: code=%d out=%q err=%q", code, helpOut.String(), helpErr.String())
	}

	errCases := []struct {
		name string
		args []string
	}{
		{"missing-args", []string{"--json"}},
		{"missing-pr-arg", []string{"acme/api", "--json"}},
		{"invalid-repo-slug", []string{"badslug", "7", "--config", cfgPath, "--json"}},
		{"non-numeric-pr", []string{"acme/api", "abc", "--config", cfgPath, "--json"}},
		{"zero-pr", []string{"acme/api", "0", "--config", cfgPath, "--json"}},
		{"unknown-flag", []string{"acme/api", "7", "--no-such-flag", "--config", cfgPath, "--json"}},
		{"missing-explicit-config", []string{"acme/api", "7", "--config", filepath.Join(t.TempDir(), "absent.yaml"), "--json"}},
		{"missing-secret-in-ram-mode", []string{"acme/api", "7", "--config", cfgPath, "--json"}},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.RunCheck(tc.args, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("expected exit 1 for %s, got %d (stdout=%q stderr=%q)", tc.name, code, stdout.String(), stderr.String())
			}
			assertJSONErrorEnvelope(t, code, stdout.String())
		})
	}

	// Query/fragment injection in repo slug must fail validation before any HTTP call.
	tok := "gh" + "p_" + strings.Repeat("SlugInj12A", 4)
	envName := "AUTO_REVIEW_CHECK_SLUG_INJ_PAT"
	t.Setenv(envName, tok)
	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	liveCfgPath := writeCheckTestConfig(t, srv.URL, envName)
	for _, badRepo := range []string{"acme/api?state=open", "acme/api#frag"} {
		t.Run("slug-injection/"+badRepo, func(t *testing.T) {
			before := httpHits.Load()
			var stdout, stderr bytes.Buffer
			code := cli.RunCheck([]string{badRepo, "7", "--vps-secrets", "--config", liveCfgPath, "--json"}, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("expected exit 1 for %q, got %d (stdout=%q stderr=%q)", badRepo, code, stdout.String(), stderr.String())
			}
			assertJSONErrorEnvelope(t, code, stdout.String())
			if got := httpHits.Load(); got != before {
				t.Fatalf("expected 0 HTTP requests for invalid repo %q, got %d", badRepo, got-before)
			}
		})
	}
}

func TestHealthProbesConfiguredForgeProfiles(t *testing.T) {
	tok := "gh" + "p_" + strings.Repeat("HlthPrb88B", 4)
	envName := "AUTO_REVIEW_HEALTH_FORGE_PAT"
	t.Setenv(envName, tok)

	var userStatus = http.StatusOK
	var repoStatus = http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"bad token"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			w.WriteHeader(userStatus)
			if userStatus == http.StatusOK {
				_, _ = w.Write([]byte(`{"login":"alice"}`))
			}
		case "/repos/acme/api":
			w.WriteHeader(repoStatus)
			if repoStatus == http.StatusOK {
				_, _ = w.Write([]byte(`{"full_name":"acme/api"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := writeCheckTestConfig(t, srv.URL, envName)
	assertNoHealthLeak := func(rawOut string) {
		t.Helper()
		if strings.Contains(rawOut, tok) {
			t.Fatal("output leaked raw secret")
		}
		assertOutputNoSecretLeak(t, strings.ReplaceAll(rawOut, filepath.Dir(cfgPath), "<tmpdir>"), tok)
	}

	type forgeHealth struct {
		Profile string `json:"profile"`
		Kind    string `json:"kind"`
		OK      bool   `json:"ok"`
		Login   string `json:"login"`
		Error   string `json:"error"`
	}
	type healthPayload struct {
		OK     bool          `json:"ok"`
		Mode   string        `json:"mode"`
		Forges []forgeHealth `json:"forges"`
	}

	var stdout, stderr bytes.Buffer
	code := cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	var hp healthPayload
	if err := json.Unmarshal(stdout.Bytes(), &hp); err != nil {
		t.Fatalf("decode health JSON: %v (raw=%q)", err, stdout.String())
	}
	if !hp.OK || len(hp.Forges) != 1 {
		t.Fatalf("expected 1 forge probe result, got %+v", hp)
	}
	if hp.Forges[0].Profile != "pat" || hp.Forges[0].Kind != "github-pat" || !hp.Forges[0].OK || hp.Forges[0].Login != "alice" || hp.Forges[0].Error != "" {
		t.Fatalf("unexpected healthy forge probe: %+v", hp.Forges[0])
	}
	assertNoHealthLeak(stdout.String() + stderr.String())

	// Text output also includes forge profile probe outcome.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "pat") || !strings.Contains(stdout.String(), "alice") {
		t.Fatalf("health text missing forge probe info: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	assertNoHealthLeak(stdout.String() + stderr.String())

	// Failing upstream reports ok=false with scrubbed error inside forges.
	userStatus = http.StatusUnauthorized
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health --json with failing forge probe exited %d (out=%q err=%q)", code, stdout.String(), stderr.String())
	}
	var hpFail healthPayload
	if err := json.Unmarshal(stdout.Bytes(), &hpFail); err != nil {
		t.Fatalf("decode failing health JSON: %v", err)
	}
	if len(hpFail.Forges) != 1 || hpFail.Forges[0].OK || strings.TrimSpace(hpFail.Forges[0].Error) == "" {
		t.Fatalf("expected failing forge probe with error, got %+v", hpFail.Forges)
	}
	assertNoHealthLeak(stdout.String() + stderr.String())
}
