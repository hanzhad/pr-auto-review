package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func assertBriefingNoSecretLeak(t *testing.T, rawOut, cfgDir string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(rawOut, sec) {
			t.Fatalf("output leaked raw secret")
		}
	}
	scrubbed := strings.ReplaceAll(rawOut, cfgDir, "<tmpdir>")
	assertOutputNoSecretLeak(t, scrubbed, secrets...)
}

func newBriefingGitHubServer(t *testing.T, expectedTok string, hasReview bool, hits *atomic.Int32, statusOverride *atomic.Int32) *httptest.Server {
	t.Helper()
	const headSHA = "3333333333333333333333333333333333333333"
	cleanBody := makeReviewMarkBody(t, headSHA, model.VerdictClean, 0)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+expectedTok {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad auth " + expectedTok})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if statusOverride != nil {
			if st := int(statusOverride.Load()); st != 0 && st != http.StatusOK {
				w.WriteHeader(st)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "upstream err " + expectedTok})
				return
			}
		}

		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"reviewer-bot","type":"User"}`))
		case "/repos/acme/api/pulls/7":
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"number": 7,
				"title": "Briefing PR",
				"body": "Closes #12\nPart of #34",
				"draft": false,
				"updated_at": "2026-03-01T12:00:00Z",
				"user": {"login": "alice", "type": "User"},
				"head": {"sha": %q, "ref": "56-topic"},
				"base": {"ref": "v2"},
				"labels": [],
				"assignees": []
			}`, headSHA)))
		case "/repos/acme/api/pulls/7/reviews":
			if !hasReview {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`[{
				"id": 1,
				"user": {"login": "reviewer-bot"},
				"commit_id": %q,
				"state": "APPROVED",
				"body": %q,
				"submitted_at": "2026-03-01T12:05:00Z"
			}]`, headSHA, cleanBody)))
		case "/graphql":
			if hits != nil {
				hits.Add(1)
			}
			rawBody, _ := io.ReadAll(r.Body)
			var req struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(rawBody, &req)
			if strings.Contains(req.Query, "closingIssuesReferences") {
				_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[]}}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"reviewer-bot"}}}`))
		case "/repos/acme/api/issues/12":
			if hits != nil {
				hits.Add(1)
			}
			_, _ = w.Write([]byte(`{
				"number": 12,
				"title": "Fix auth race",
				"body": "Closing issue full body detail.",
				"state": "open",
				"html_url": "https://github.com/acme/api/issues/12"
			}`))
		case "/repos/acme/api/issues/34":
			if hits != nil {
				hits.Add(1)
			}
			_, _ = w.Write([]byte(`{
				"number": 34,
				"title": "Parent tracker epic",
				"body": "Unrelated parent narrative.\n\n## Acceptance Criteria\n- [ ] Accept criterion alpha\n",
				"state": "open",
				"html_url": "https://github.com/acme/api/issues/34"
			}`))
		case "/repos/acme/api/issues/56":
			if hits != nil {
				hits.Add(1)
			}
			_, _ = w.Write([]byte(`{
				"number": 56,
				"title": "Branch topic issue",
				"body": "## Acceptance Criteria\n- [ ] Branch criterion beta\n",
				"state": "open",
				"html_url": "https://github.com/acme/api/issues/56"
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunCheckBriefingExplicitAndDefaultAuth(t *testing.T) {
	forgeTok := "tr-pat-" + strings.Repeat("ForgeChk11", 3)
	trackerTok := "tr-pat-" + strings.Repeat("TrackChk22", 3)
	t.Setenv("AUTO_REVIEW_BRIEF_FORGE_PAT", forgeTok)
	t.Setenv("AUTO_REVIEW_BRIEF_TRACKER_PAT", trackerTok)

	var forgeTrackerHits atomic.Int32
	var trackerHits atomic.Int32
	forgeSrv := newBriefingGitHubServer(t, forgeTok, true, &forgeTrackerHits, nil)
	trackerSrv := newBriefingGitHubServer(t, trackerTok, false, &trackerHits, nil)

	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")

	cfgExplicit := filepath.Join(dir, "explicit.yaml")
	explicitYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      forge-pat: AUTO_REVIEW_BRIEF_FORGE_PAT
      tracker-pat: AUTO_REVIEW_BRIEF_TRACKER_PAT
auth:
  forge_pat:
    kind: github-pat
    token_secret: forge-pat
    base_url: %q
  tracker_pat:
    kind: github-pat
    token_secret: tracker-pat
    base_url: %q
defaults:
  forge: github
  forge_auth: forge_pat
  tracker: github-issues
repos:
  - repo: acme/api
    tracker_auth: tracker_pat
`, rtDir, forgeSrv.URL, trackerSrv.URL)
	if err := os.WriteFile(cfgExplicit, []byte(explicitYAML), 0o600); err != nil {
		t.Fatalf("write explicit config: %v", err)
	}

	// Explicit tracker_auth (--json): uses tracker_pat server and emits briefing context.
	var stdout, stderr bytes.Buffer
	code := cli.RunCheck([]string{"acme/api", "7", "--briefing", "--vps-secrets", "--config", cfgExplicit, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("check --briefing --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	payload := decodeJSONObject(t, stdout.String())
	if ok, _ := payload["ok"].(bool); !ok {
		t.Fatalf("expected ok=true, got %v", payload)
	}
	if reviewed, _ := payload["reviewed"].(bool); !reviewed {
		t.Fatalf("expected reviewed=true, got %v", payload)
	}
	if trackerHits.Load() == 0 || forgeTrackerHits.Load() != 0 {
		t.Fatalf("expected tracker_auth hits on trackerSrv (tracker=%d forge=%d)", trackerHits.Load(), forgeTrackerHits.Load())
	}
	jsonOut := stdout.String()
	for _, want := range []string{"#12", "Fix auth race", "Closing issue full body detail.", "#34", "Parent tracker epic", "Accept criterion alpha"} {
		if !strings.Contains(jsonOut, want) {
			t.Fatalf("check --briefing --json missing %q in %s", want, jsonOut)
		}
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, trackerTok)

	// Text mode (--briefing without --json) emits readable briefing context.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunCheck([]string{"acme/api", "7", "--briefing", "--vps-secrets", "--config", cfgExplicit}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("check --briefing text failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	textOut := stdout.String()
	if strings.HasPrefix(strings.TrimSpace(textOut), "{") {
		t.Fatalf("expected non-JSON text output, got %q", textOut)
	}
	for _, want := range []string{"#12", "Fix auth race", "Closing issue full body detail."} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("check --briefing text missing %q in %s", want, textOut)
		}
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, trackerTok)

	// Omitted tracker_auth defaults to forge_auth.
	cfgDefault := filepath.Join(dir, "default.yaml")
	defaultYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      forge-pat: AUTO_REVIEW_BRIEF_FORGE_PAT
auth:
  forge_pat:
    kind: github-pat
    token_secret: forge-pat
    base_url: %q
defaults:
  forge: github
  forge_auth: forge_pat
  tracker: github-issues
repos:
  - repo: acme/api
`, rtDir, forgeSrv.URL)
	if err := os.WriteFile(cfgDefault, []byte(defaultYAML), 0o600); err != nil {
		t.Fatalf("write default config: %v", err)
	}

	beforeTracker := trackerHits.Load()
	stdout.Reset()
	stderr.Reset()
	code = cli.RunCheck([]string{"acme/api", "7", "--briefing", "--vps-secrets", "--config", cfgDefault, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("check --briefing default tracker_auth failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if trackerHits.Load() != beforeTracker || forgeTrackerHits.Load() == 0 {
		t.Fatalf("expected tracker_auth to default to forge_auth (tracker=%d->%d forge=%d)", beforeTracker, trackerHits.Load(), forgeTrackerHits.Load())
	}
	if !strings.Contains(stdout.String(), "Fix auth race") {
		t.Fatalf("defaulted briefing missing issue context: %s", stdout.String())
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, trackerTok)

	// Unreviewed PR with --briefing still exits 2 while resolving briefing.
	unrevSrv := newBriefingGitHubServer(t, forgeTok, false, nil, nil)
	cfgUnrev := filepath.Join(dir, "unrev.yaml")
	unrevYAML := strings.ReplaceAll(defaultYAML, forgeSrv.URL, unrevSrv.URL)
	if err := os.WriteFile(cfgUnrev, []byte(unrevYAML), 0o600); err != nil {
		t.Fatalf("write unrev config: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.RunCheck([]string{"acme/api", "7", "--briefing", "--vps-secrets", "--config", cfgUnrev, "--json"}, &stdout, &stderr)
	if code != 4 {
		t.Fatalf("unreviewed check --briefing exit = %d, want 4 (out=%q err=%q)", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "Fix auth race") {
		t.Fatalf("unreviewed check --briefing missing issue context: %s", stdout.String())
	}

	// Invalid flags and errors with --briefing fail cleanly with scrubbed JSON error envelope.
	errCases := [][]string{
		{"acme/api", "7", "--briefing", "--no-such-flag", "--config", cfgExplicit, "--json"},
		{"acme/api", "7", "--briefing=maybe", "--config", cfgExplicit, "--json"},
		{"badslug", "7", "--briefing", "--config", cfgExplicit, "--json"},
		{"acme/api", "7", "--briefing", "--config", cfgExplicit, "--json"}, // missing secret in ram mode
	}
	for _, args := range errCases {
		stdout.Reset()
		stderr.Reset()
		code = cli.RunCheck(args, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("expected exit 1 for %v, got %d (out=%q err=%q)", args, code, stdout.String(), stderr.String())
		}
		assertJSONErrorEnvelope(t, code, stdout.String())
		assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, trackerTok)
	}
}

func TestRunHealthProbesTrackerProfilesAndScrubsErrors(t *testing.T) {
	forgeTok := "tr-pat-" + strings.Repeat("HlthForge3", 3)
	trackerTok := "tr-pat-" + strings.Repeat("HlthTrack4", 3)
	t.Setenv("AUTO_REVIEW_HLTH_FORGE_PAT", forgeTok)
	t.Setenv("AUTO_REVIEW_HLTH_TRACKER_PAT", trackerTok)

	var trackerStatus atomic.Int32
	trackerStatus.Store(http.StatusOK)

	forgeSrv := newBriefingGitHubServer(t, forgeTok, true, nil, nil)
	trackerSrv := newBriefingGitHubServer(t, trackerTok, false, nil, &trackerStatus)

	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")
	cfgPath := filepath.Join(dir, "health.yaml")
	cfgYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      forge-pat: AUTO_REVIEW_HLTH_FORGE_PAT
      tracker-pat: AUTO_REVIEW_HLTH_TRACKER_PAT
auth:
  forge_pat:
    kind: github-pat
    token_secret: forge-pat
    base_url: %q
  tracker_pat:
    kind: github-pat
    token_secret: tracker-pat
    base_url: %q
defaults:
  forge: github
  forge_auth: forge_pat
  tracker: github-issues
  tracker_auth: tracker_pat
repos:
  - repo: acme/api
`, rtDir, forgeSrv.URL, trackerSrv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write health config: %v", err)
	}

	type trackerHealth struct {
		Profile string `json:"profile"`
		Kind    string `json:"kind"`
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
	}
	type healthPayload struct {
		OK       bool            `json:"ok"`
		Mode     string          `json:"mode"`
		Trackers []trackerHealth `json:"trackers"`
	}

	// Healthy tracker probe in --json and text modes.
	var stdout, stderr bytes.Buffer
	code := cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	var hp healthPayload
	if err := json.Unmarshal(stdout.Bytes(), &hp); err != nil {
		t.Fatalf("decode health JSON: %v (raw=%q)", err, stdout.String())
	}
	if !hp.OK || len(hp.Trackers) != 1 {
		t.Fatalf("expected 1 tracker probe result, got %+v (raw=%s)", hp, stdout.String())
	}
	got := hp.Trackers[0]
	if got.Profile != "tracker_pat" || got.Kind != "github-issues" || !got.OK || got.Error != "" {
		t.Fatalf("unexpected healthy tracker probe: %+v", got)
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, trackerTok)

	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "github-issues") {
		t.Fatalf("health text missing tracker info: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, trackerTok)

	// Defaulted tracker_auth (omitted) probes forge_auth as github-issues tracker.
	cfgDefault := filepath.Join(dir, "health-default.yaml")
	defaultYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      forge-pat: AUTO_REVIEW_HLTH_FORGE_PAT
auth:
  forge_pat:
    kind: github-pat
    token_secret: forge-pat
    base_url: %q
defaults:
  forge: github
  forge_auth: forge_pat
  tracker: github-issues
repos:
  - repo: acme/api
`, rtDir, forgeSrv.URL)
	if err := os.WriteFile(cfgDefault, []byte(defaultYAML), 0o600); err != nil {
		t.Fatalf("write default health config: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgDefault, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health defaulted --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	var hpDef healthPayload
	if err := json.Unmarshal(stdout.Bytes(), &hpDef); err != nil {
		t.Fatalf("decode defaulted health JSON: %v", err)
	}
	if len(hpDef.Trackers) != 1 || hpDef.Trackers[0].Profile != "forge_pat" || hpDef.Trackers[0].Kind != "github-issues" || !hpDef.Trackers[0].OK {
		t.Fatalf("unexpected defaulted tracker probe: %+v", hpDef.Trackers)
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, trackerTok)

	// Failing tracker probe reports ok=false with scrubbed error in --json.
	trackerStatus.Store(http.StatusUnauthorized)
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health failing tracker --json exited %d (out=%q err=%q)", code, stdout.String(), stderr.String())
	}
	var hpFail healthPayload
	if err := json.Unmarshal(stdout.Bytes(), &hpFail); err != nil {
		t.Fatalf("decode failing health JSON: %v", err)
	}
	if len(hpFail.Trackers) != 1 || hpFail.Trackers[0].OK || strings.TrimSpace(hpFail.Trackers[0].Error) == "" {
		t.Fatalf("expected failing tracker probe with scrubbed error, got %+v", hpFail.Trackers)
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, trackerTok)
}
