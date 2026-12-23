package cli_test

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func writeAppPEMKey(t *testing.T, path string) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey: %v", err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE " + "KEY", Bytes: der}))
	if err := os.WriteFile(path, []byte(pemText), 0o600); err != nil {
		t.Fatalf("write pem file: %v", err)
	}
	return key, pemText
}

func writeAppConfig(t *testing.T, dir, baseURL, pemPath string) string {
	t.Helper()
	rtDir := filepath.Join(dir, "rt")
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    files:
      app-key: %q
auth:
  app:
    kind: github-app
    app_id: 42
    installation_id: 84
    private_key_secret: app-key
    base_url: %q
defaults:
  forge: github
  forge_auth: app
repos:
  - repo: acme/api
`, rtDir, pemPath, baseURL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return cfgPath
}

func verifyCLIAppJWT(t *testing.T, authHeader string, pub *rsa.PublicKey, wantAppID int64) string {
	t.Helper()
	if !strings.HasPrefix(authHeader, "Bearer ") {
		t.Fatalf("expected Bearer JWT, got %q", authHeader)
	}
	tok := strings.TrimPrefix(authHeader, "Bearer ")
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode JWT header: %v", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil || hdr.Alg != "RS256" {
		t.Fatalf("JWT header = %q (err=%v), want alg=RS256", string(hdrRaw), err)
	}
	payRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode JWT payload: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(payRaw))
	dec.UseNumber()
	var claims map[string]any
	if err := dec.Decode(&claims); err != nil {
		t.Fatalf("decode JWT claims: %v", err)
	}
	wantIss := strconv.FormatInt(wantAppID, 10)
	switch v := claims["iss"].(type) {
	case json.Number:
		if v.String() != wantIss {
			t.Fatalf("JWT iss = %s, want %s", v.String(), wantIss)
		}
	case string:
		if v != wantIss {
			t.Fatalf("JWT iss = %q, want %q", v, wantIss)
		}
	default:
		t.Fatalf("JWT iss missing or unexpected type %T", claims["iss"])
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode JWT sig: %v", err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("JWT signature verify: %v", err)
	}
	return tok
}

func assertNoAppCLILeak(t *testing.T, rawOut, tmpDir string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(rawOut, sec) {
			t.Fatal("output leaked raw secret")
		}
		for _, line := range strings.Split(strings.ReplaceAll(sec, "\r\n", "\n"), "\n") {
			if len(line) >= 16 && strings.Contains(rawOut, line) {
				t.Fatal("output leaked multi-line secret line")
			}
		}
	}
	scrubbed := strings.ReplaceAll(rawOut, tmpDir, "<tmpdir>")
	assertOutputNoSecretLeak(t, scrubbed, secrets...)
}

func TestHealthProbesGitHubAppProfile(t *testing.T) {
	dir := t.TempDir()
	pemPath := filepath.Join(dir, "app.pem")
	key, pemText := writeAppPEMKey(t, pemPath)
	instTok := "inst-tok-" + strings.Repeat("AppHlth91", 3)

	var appStatus atomic.Int32
	appStatus.Store(http.StatusOK)
	var mu sync.Mutex
	var lastJWT string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			jwtStr := verifyCLIAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42)
			mu.Lock()
			lastJWT = jwtStr
			mu.Unlock()
			st := int(appStatus.Load())
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = w.Write([]byte(`{"id":42,"slug":"my-app","name":"My App"}`))
			} else {
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad jwt " + jwtStr + " " + pemText})
			}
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
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := writeAppConfig(t, dir, srv.URL, pemPath)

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
	got := hp.Forges[0]
	if got.Profile != "app" || got.Kind != "github-app" || !got.OK || got.Login != "my-app[bot]" || got.Error != "" {
		t.Fatalf("unexpected github-app health probe: %+v", got)
	}
	mu.Lock()
	capturedJWT := lastJWT
	mu.Unlock()
	assertNoAppCLILeak(t, stdout.String()+stderr.String(), dir, pemText, instTok, capturedJWT)

	// Text output includes github-app profile probe info.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "github-app") || !strings.Contains(stdout.String(), "my-app[bot]") {
		t.Fatalf("health text missing github-app probe info: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	assertNoAppCLILeak(t, stdout.String()+stderr.String(), dir, pemText, instTok, capturedJWT)

	// Failing upstream reports ok=false with scrubbed error inside forges.
	appStatus.Store(http.StatusUnauthorized)
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health --json with failing github-app exited %d (out=%q err=%q)", code, stdout.String(), stderr.String())
	}
	var hpFail healthPayload
	if err := json.Unmarshal(stdout.Bytes(), &hpFail); err != nil {
		t.Fatalf("decode failing health JSON: %v", err)
	}
	if len(hpFail.Forges) != 1 || hpFail.Forges[0].OK || strings.TrimSpace(hpFail.Forges[0].Error) == "" {
		t.Fatalf("expected failing github-app probe with error, got %+v", hpFail.Forges)
	}
	mu.Lock()
	capturedJWT = lastJWT
	mu.Unlock()
	assertNoAppCLILeak(t, stdout.String()+stderr.String(), dir, pemText, instTok, capturedJWT)
}

func TestRunCheckWithGitHubAppProfile(t *testing.T) {
	const (
		headSHA = "2222222222222222222222222222222222222222"
		oldSHA  = "1111111111111111111111111111111111111111"
	)
	dir := t.TempDir()
	pemPath := filepath.Join(dir, "app.pem")
	key, pemText := writeAppPEMKey(t, pemPath)
	instTok := "inst-tok-" + strings.Repeat("AppCheck7", 3)

	cleanBody := makeReviewMarkBody(t, headSHA, model.VerdictClean, 0)
	findingsBody := makeReviewMarkBody(t, headSHA, model.VerdictFindings, 2)
	staleBody := makeReviewMarkBody(t, oldSHA, model.VerdictClean, 0)

	type reviewFixture struct {
		ID       int64
		Author   string
		CommitID string
		State    string
		Body     string
	}
	var currentReviews []reviewFixture
	var prStatus = http.StatusOK
	var mu sync.Mutex
	var lastJWT string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			jwtStr := verifyCLIAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42)
			mu.Lock()
			lastJWT = jwtStr
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":42,"slug":"my-app"}`))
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
		case r.URL.Path == "/repos/acme/api/pulls/7":
			if r.Header.Get("Authorization") != "Bearer "+instTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if prStatus != http.StatusOK {
				w.WriteHeader(prStatus)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "missing Bearer " + instTok + " " + pemText})
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"number": 7,
				"title": "App check PR",
				"body": "",
				"draft": false,
				"updated_at": "2026-03-01T12:00:00Z",
				"user": {"login": "alice", "type": "User"},
				"head": {"sha": %q, "ref": "feat/app"},
				"base": {"ref": "v2"},
				"labels": [],
				"assignees": []
			}`, headSHA)))
		case r.URL.Path == "/repos/acme/api/pulls/7/reviews":
			if r.Header.Get("Authorization") != "Bearer "+instTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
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
					ID: rv.ID, CommitID: rv.CommitID, State: rv.State, Body: rv.Body, SubmittedAt: "2026-03-01T12:05:00Z",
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

	cfgPath := writeAppConfig(t, dir, srv.URL, pemPath)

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
		{"clean-bot-review", []reviewFixture{{1, "my-app[bot]", headSHA, "APPROVED", cleanBody}}, 0, true, "clean", 0, false, headSHA},
		{"findings-bot-review", []reviewFixture{{2, "my-app[bot]", headSHA, "REQUEST_CHANGES", findingsBody}}, 3, true, "findings", 2, false, headSHA},
		{"other-bot-ignored", []reviewFixture{{3, "other-bot[bot]", headSHA, "APPROVED", cleanBody}}, 4, false, "", 0, false, ""},
		{"stale-bot-review", []reviewFixture{{4, "my-app[bot]", oldSHA, "APPROVED", staleBody}}, 4, false, "", 0, true, oldSHA},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			currentReviews = tc.reviews
			var stdout, stderr bytes.Buffer
			code := cli.RunCheck([]string{"acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", code, tc.wantCode, stdout.String(), stderr.String())
			}
			var p checkPayload
			if err := json.Unmarshal(stdout.Bytes(), &p); err != nil {
				t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
			}
			if !p.OK || p.Repo != "acme/api" || p.PR != 7 || p.HeadSHA != headSHA ||
				p.Reviewed != tc.wantReviewed || p.Verdict != tc.wantVerdict ||
				p.Findings != tc.wantFindings || p.Stale != tc.wantStale || p.ReviewSHA != tc.wantReviewSHA {
				t.Fatalf("unexpected check payload: %+v", p)
			}
		})
	}

	prStatus = http.StatusNotFound
	var errOut, errStderr bytes.Buffer
	code := cli.RunCheck([]string{"acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json"}, &errOut, &errStderr)
	if code != 1 {
		t.Fatalf("expected exit 1 on PR 404, got %d (stdout=%q)", code, errOut.String())
	}
	assertJSONErrorEnvelope(t, code, errOut.String())
	mu.Lock()
	capturedJWT := lastJWT
	mu.Unlock()
	assertNoAppCLILeak(t, errOut.String()+errStderr.String(), dir, pemText, instTok, capturedJWT)
}

func TestRepoAddGitHubAppWiring(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	seed := `version: 2
auth:
  gh-app:
    kind: github-app
    app_id: 42
    installation_id: 84
    private_key_secret: app-key
  gh-pat:
    kind: github-pat
    token_secret: pat-tok
defaults:
  publish_check_run: true
`
	if err := os.WriteFile(cfgPath, []byte(seed), 0o600); err != nil {
		t.Fatalf("write seed config: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := cli.RunRepo([]string{
		"add", "acme/api", "--forge", "github", "--forge-auth", "gh-app", "--no-verify", "--config", cfgPath, "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo add gh-app failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].Forge != "github" || cfg.Repos[0].ForgeAuth != "gh-app" {
		t.Fatalf("unexpected repo config: %+v", cfg.Repos)
	}

	// Unknown forge_auth profile fails strict validation.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{
		"add", "acme/api", "--update", "--forge-auth", "missing-app", "--no-verify", "--config", cfgPath, "--json",
	}, &stdout, &stderr)
	assertJSONErrorEnvelope(t, code, stdout.String())

	// github-pat paired with publish_check_run: true is rejected while github-app succeeds.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{
		"add", "acme/webapp", "--forge", "github", "--forge-auth", "gh-pat", "--no-verify", "--config", cfgPath, "--json",
	}, &stdout, &stderr)
	assertJSONErrorEnvelope(t, code, stdout.String())
}

func TestHealthProbesGitHubAppWithoutInstallationID(t *testing.T) {
	dir := t.TempDir()
	pemPath := filepath.Join(dir, "app.pem")
	key, pemText := writeAppPEMKey(t, pemPath)

	var appCalls, instCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/app" {
			appCalls.Add(1)
			verifyCLIAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42)
			_, _ = w.Write([]byte(`{"id":42,"slug":"auto-app","name":"Auto App"}`))
			return
		}
		instCalls.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	rtDir := filepath.Join(dir, "rt")
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    files:
      app-key: %q
auth:
  app:
    kind: github-app
    app_id: 42
    private_key_secret: app-key
    base_url: %q
defaults:
  forge: github
  forge_auth: app
  tracker: github-issues
repos:
  - repo: acme/api
`, rtDir, pemPath, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health --json failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	var hp struct {
		OK     bool `json:"ok"`
		Forges []struct {
			Profile string `json:"profile"`
			Kind    string `json:"kind"`
			OK      bool   `json:"ok"`
			Login   string `json:"login"`
			Error   string `json:"error"`
		} `json:"forges"`
		Trackers []struct {
			Profile string `json:"profile"`
			Kind    string `json:"kind"`
			OK      bool   `json:"ok"`
			Error   string `json:"error"`
		} `json:"trackers"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &hp); err != nil {
		t.Fatalf("decode health JSON: %v (raw=%q)", err, stdout.String())
	}
	if !hp.OK || len(hp.Forges) != 1 || !hp.Forges[0].OK || hp.Forges[0].Login != "auto-app[bot]" {
		t.Fatalf("unexpected forge health without installation_id: %+v", hp)
	}
	if len(hp.Trackers) != 1 || !hp.Trackers[0].OK {
		t.Fatalf("unexpected tracker health without installation_id: %+v", hp)
	}
	if appCalls.Load() < 2 || instCalls.Load() != 0 {
		t.Fatalf("expected GET /app probes without installation token calls: app=%d inst=%d", appCalls.Load(), instCalls.Load())
	}
	assertNoAppCLILeak(t, stdout.String()+stderr.String(), dir, pemText)
}
