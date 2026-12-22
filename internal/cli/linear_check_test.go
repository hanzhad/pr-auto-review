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
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func newLinearCheckGitHubServer(t *testing.T, expectedTok string) *httptest.Server {
	t.Helper()
	const headSHA = "abcdef1234567890abcdef1234567890abcdef12"
	cleanBody := makeReviewMarkBody(t, headSHA, model.VerdictClean, 0)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+expectedTok {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad auth " + expectedTok})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"reviewer-bot","type":"User"}`))
		case "/repos/acme/api":
			_, _ = w.Write([]byte(`{"full_name":"acme/api"}`))
		case "/repos/acme/api/pulls/7", "/repos/acme/api/pulls/8":
			num := 7
			if strings.HasSuffix(r.URL.Path, "/8") {
				num = 8
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"number": %d,
				"title": "[ENG-12] Wire linear briefing",
				"body": "Implements OPS2-34 and QA-56.\nFollow up INFRA-77.",
				"draft": false,
				"updated_at": "2026-03-01T12:00:00Z",
				"user": {"login": "alice", "type": "User"},
				"head": {"sha": %q, "ref": "feat/SEC-88-linear"},
				"base": {"ref": "v2"},
				"labels": [],
				"assignees": []
			}`, num, headSHA)))
		case "/repos/acme/api/pulls/7/reviews":
			_, _ = w.Write([]byte(fmt.Sprintf(`[{
				"id": 1,
				"user": {"login": "reviewer-bot"},
				"commit_id": %q,
				"state": "APPROVED",
				"body": %q,
				"submitted_at": "2026-03-01T12:05:00Z"
			}]`, headSHA, cleanBody)))
		case "/repos/acme/api/pulls/8/reviews":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newLinearCLIMockServer(t *testing.T, expectedAuth string, hits *atomic.Int32, statusOverride *atomic.Int32) *httptest.Server {
	t.Helper()
	issues := map[string]struct{ title, state, desc string }{
		"ENG-12":  {"Linear tracker factory", "In Progress", "Route linear tracker profile via factory."},
		"OPS2-34": {"Briefing markdown format", "Todo", "Render structured task briefing context."},
		"QA-56":   {"CLI health verification", "In Review", "Probe linear viewer GraphQL reachability."},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != expectedAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]string{{"message": "bad auth " + expectedAuth}},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if statusOverride != nil {
			if st := int(statusOverride.Load()); st != 0 && st != http.StatusOK {
				w.WriteHeader(st)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]string{{"message": "linear error " + expectedAuth}},
				})
				return
			}
		}
		if hits != nil {
			hits.Add(1)
		}
		rawBody, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(rawBody, &req)
		if strings.Contains(req.Query, "viewer") {
			_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"viewer-1","name":"Linear Bot"}}}`))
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
			item, ok := issues[key]
			if !ok {
				_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"issue": map[string]any{
						"id":          "id-" + key,
						"identifier":  key,
						"title":       item.title,
						"description": item.desc,
						"url":         "https://linear.app/acme/issue/" + key,
						"state":       map[string]string{"name": item.state},
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunCheckBriefingWithLinearTracker(t *testing.T) {
	forgeTok := "gh" + "p_" + strings.Repeat("LinChkFg", 5) + "XYZ"
	linAPIKey := "lin_" + "api_" + strings.Repeat("LinChkAp", 4) + "QRS"
	linOAuthTok := "lin_" + "oauth_" + strings.Repeat("LinChkOa", 4) + "WXY9"

	t.Setenv("AUTO_REVIEW_LIN_CHK_FORGE", forgeTok)
	t.Setenv("AUTO_REVIEW_LIN_CHK_API", linAPIKey)
	t.Setenv("AUTO_REVIEW_LIN_CHK_OAUTH", linOAuthTok)

	var apiHits atomic.Int32
	var apiStatus atomic.Int32
	var oauthHits atomic.Int32

	ghSrv := newLinearCheckGitHubServer(t, forgeTok)
	linAPISrv := newLinearCLIMockServer(t, linAPIKey, &apiHits, &apiStatus)
	linOAuthSrv := newLinearCLIMockServer(t, "Bearer "+linOAuthTok, &oauthHits, nil)

	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")

	cfgDefaults := filepath.Join(dir, "defaults.yaml")
	defaultsYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      forge-pat: AUTO_REVIEW_LIN_CHK_FORGE
      lin-api: AUTO_REVIEW_LIN_CHK_API
      lin-oauth: AUTO_REVIEW_LIN_CHK_OAUTH
auth:
  forge_pat:
    kind: github-pat
    token_secret: forge-pat
    base_url: %q
  lin_api:
    kind: linear
    token_secret: lin-api
    endpoint: %q
  lin_oauth:
    kind: linear
    token_secret: lin-oauth
    endpoint: %q
    oauth: true
defaults:
  forge: github
  forge_auth: forge_pat
  tracker: linear
  tracker_auth: lin_api
repos:
  - repo: acme/api
`, rtDir, ghSrv.URL, linAPISrv.URL, linOAuthSrv.URL)
	if err := os.WriteFile(cfgDefaults, []byte(defaultsYAML), 0o600); err != nil {
		t.Fatalf("write defaults config: %v", err)
	}

	// Defaults tracker=linear in --json mode.
	var stdout, stderr bytes.Buffer
	code := cli.RunCheck([]string{"acme/api", "7", "--briefing", "--vps-secrets", "--config", cfgDefaults, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("check --briefing --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if apiHits.Load() == 0 {
		t.Fatal("expected Linear API mock hits")
	}
	payload := decodeJSONObject(t, stdout.String())
	if ok, _ := payload["ok"].(bool); !ok {
		t.Fatalf("expected ok=true, got %v", payload)
	}
	brief, _ := payload["briefing"].(map[string]any)
	if brief == nil {
		t.Fatalf("missing briefing object in %s", stdout.String())
	}
	if int(brief["fetched"].(float64)) != 3 {
		t.Fatalf("briefing.fetched = %v, want 3", brief["fetched"])
	}
	jsonOut := stdout.String()
	for _, want := range []string{
		"ENG-12", "Linear tracker factory", "Route linear tracker profile via factory.",
		"OPS2-34", "Briefing markdown format",
		"QA-56", "CLI health verification",
		"INFRA-77", "SEC-88",
	} {
		if !strings.Contains(jsonOut, want) {
			t.Fatalf("check --briefing --json missing %q in %s", want, jsonOut)
		}
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, linAPIKey, linOAuthTok)

	// Text mode (--briefing without --json) emits readable Linear briefing.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunCheck([]string{"acme/api", "7", "--briefing", "--vps-secrets", "--config", cfgDefaults}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("check --briefing text failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	textOut := stdout.String()
	if strings.HasPrefix(strings.TrimSpace(textOut), "{") {
		t.Fatalf("expected non-JSON text output, got %q", textOut)
	}
	for _, want := range []string{"ENG-12", "Linear tracker factory", "OPS2-34", "QA-56"} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("check --briefing text missing %q in %s", want, textOut)
		}
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, linAPIKey, linOAuthTok)

	// Unreviewed PR (#8) with --briefing still exits 2 while returning Linear briefing.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunCheck([]string{"acme/api", "8", "--briefing", "--vps-secrets", "--config", cfgDefaults, "--json"}, &stdout, &stderr)
	if code != 4 {
		t.Fatalf("unreviewed check --briefing exit = %d, want 4 (out=%q err=%q)", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "ENG-12") || !strings.Contains(stdout.String(), "Linear tracker factory") {
		t.Fatalf("unreviewed check --briefing missing Linear context: %s", stdout.String())
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, linAPIKey, linOAuthTok)

	// Repo-level override: defaults=github-issues, repo=linear with OAuth profile.
	cfgOverride := filepath.Join(dir, "override.yaml")
	overrideYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      forge-pat: AUTO_REVIEW_LIN_CHK_FORGE
      lin-oauth: AUTO_REVIEW_LIN_CHK_OAUTH
auth:
  forge_pat:
    kind: github-pat
    token_secret: forge-pat
    base_url: %q
  lin_oauth:
    kind: linear
    token_secret: lin-oauth
    endpoint: %q
    oauth: true
defaults:
  forge: github
  forge_auth: forge_pat
  tracker: github-issues
repos:
  - repo: acme/api
    tracker: linear
    tracker_auth: lin_oauth
`, rtDir, ghSrv.URL, linOAuthSrv.URL)
	if err := os.WriteFile(cfgOverride, []byte(overrideYAML), 0o600); err != nil {
		t.Fatalf("write override config: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.RunCheck([]string{"acme/api", "7", "--briefing", "--vps-secrets", "--config", cfgOverride, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo override check --briefing failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if oauthHits.Load() == 0 {
		t.Fatal("expected Linear OAuth mock server hits on repo override")
	}
	if !strings.Contains(stdout.String(), "Linear tracker factory") {
		t.Fatalf("repo override briefing missing Linear issue: %s", stdout.String())
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, linAPIKey, linOAuthTok)

	// Upstream Linear HTTP 500 does not crash check --briefing and leaks zero secrets.
	apiStatus.Store(http.StatusInternalServerError)
	stdout.Reset()
	stderr.Reset()
	code = cli.RunCheck([]string{"acme/api", "7", "--briefing", "--vps-secrets", "--config", cfgDefaults, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("check --briefing with Linear HTTP 500 exited %d, want 0 (out=%q err=%q)", code, stdout.String(), stderr.String())
	}
	errBriefPayload := decodeJSONObject(t, stdout.String())
	errBrief, _ := errBriefPayload["briefing"].(map[string]any)
	if errBrief == nil {
		t.Fatalf("expected briefing object even when Linear issues unreadable: %s", stdout.String())
	}
	unreadableRaw, _ := errBrief["unreadable"].([]any)
	if len(unreadableRaw) != 3 {
		t.Fatalf("expected 3 unreadable Linear keys on HTTP 500, got %v", errBrief["unreadable"])
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, linAPIKey, linOAuthTok)

	// Missing Linear secret in RAM mode (without --vps-secrets) fails cleanly without leaks.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunCheck([]string{"acme/api", "7", "--briefing", "--config", cfgDefaults, "--json"}, &stdout, &stderr)
	assertJSONErrorEnvelope(t, code, stdout.String())
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, linAPIKey, linOAuthTok)
}

func TestRunHealthProbesLinearTrackerProfiles(t *testing.T) {
	forgeTok := "gh" + "p_" + strings.Repeat("LinHlthF", 5) + "XYZ"
	linAPIKey := "lin_" + "api_" + strings.Repeat("LinHlthA", 4) + "QRS"
	linOAuthTok := "lin_" + "oauth_" + strings.Repeat("LinHlthO", 4) + "WXY9"

	t.Setenv("AUTO_REVIEW_LIN_HLTH_FORGE", forgeTok)
	t.Setenv("AUTO_REVIEW_LIN_HLTH_API", linAPIKey)
	t.Setenv("AUTO_REVIEW_LIN_HLTH_OAUTH", linOAuthTok)

	var apiStatus atomic.Int32
	ghSrv := newLinearCheckGitHubServer(t, forgeTok)
	linAPISrv := newLinearCLIMockServer(t, linAPIKey, nil, &apiStatus)
	linOAuthSrv := newLinearCLIMockServer(t, "Bearer "+linOAuthTok, nil, nil)

	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")
	cfgPath := filepath.Join(dir, "health-linear.yaml")
	cfgYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      forge-pat: AUTO_REVIEW_LIN_HLTH_FORGE
      lin-api: AUTO_REVIEW_LIN_HLTH_API
      lin-oauth: AUTO_REVIEW_LIN_HLTH_OAUTH
auth:
  forge_pat:
    kind: github-pat
    token_secret: forge-pat
    base_url: %q
  lin_api:
    kind: linear
    token_secret: lin-api
    endpoint: %q
  lin_oauth:
    kind: linear
    token_secret: lin-oauth
    endpoint: %q
    oauth: true
defaults:
  forge: github
  forge_auth: forge_pat
  tracker: linear
  tracker_auth: lin_api
repos:
  - repo: acme/api
    tracker: linear
    tracker_auth: lin_oauth
`, rtDir, ghSrv.URL, linAPISrv.URL, linOAuthSrv.URL)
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

	// Healthy Linear tracker probes in --json mode.
	var stdout, stderr bytes.Buffer
	code := cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	var hp healthPayload
	if err := json.Unmarshal(stdout.Bytes(), &hp); err != nil {
		t.Fatalf("decode health JSON: %v (raw=%q)", err, stdout.String())
	}
	if !hp.OK || len(hp.Trackers) != 2 {
		t.Fatalf("expected 2 linear tracker probes, got %+v (raw=%s)", hp, stdout.String())
	}
	slices.SortFunc(hp.Trackers, func(a, b trackerHealth) int {
		return strings.Compare(a.Profile, b.Profile)
	})
	if hp.Trackers[0].Profile != "lin_api" || hp.Trackers[0].Kind != "linear" || !hp.Trackers[0].OK || hp.Trackers[0].Error != "" ||
		hp.Trackers[1].Profile != "lin_oauth" || hp.Trackers[1].Kind != "linear" || !hp.Trackers[1].OK || hp.Trackers[1].Error != "" {
		t.Fatalf("unexpected healthy linear tracker probes: %+v", hp.Trackers)
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, linAPIKey, linOAuthTok)

	// Text mode includes linear tracker probes without leaks.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health text failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	for _, want := range []string{"linear", "lin_api", "lin_oauth"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("health text missing %q in %q", want, stdout.String())
		}
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, linAPIKey, linOAuthTok)

	// Failing Linear health probe reports ok=false with scrubbed error.
	apiStatus.Store(http.StatusUnauthorized)
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health failing linear --json exited %d (out=%q err=%q)", code, stdout.String(), stderr.String())
	}
	var hpFail healthPayload
	if err := json.Unmarshal(stdout.Bytes(), &hpFail); err != nil {
		t.Fatalf("decode failing health JSON: %v", err)
	}
	if len(hpFail.Trackers) != 2 {
		t.Fatalf("expected 2 tracker probes, got %+v", hpFail.Trackers)
	}
	byProf := map[string]trackerHealth{}
	for _, tr := range hpFail.Trackers {
		byProf[tr.Profile] = tr
	}
	if byProf["lin_api"].OK || strings.TrimSpace(byProf["lin_api"].Error) == "" {
		t.Fatalf("expected failing lin_api probe with scrubbed error, got %+v", byProf["lin_api"])
	}
	if !byProf["lin_oauth"].OK {
		t.Fatalf("expected lin_oauth probe to remain healthy, got %+v", byProf["lin_oauth"])
	}
	assertBriefingNoSecretLeak(t, stdout.String()+stderr.String(), dir, forgeTok, linAPIKey, linOAuthTok)
}
