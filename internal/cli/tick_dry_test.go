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
	"sync/atomic"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/cli"
)

func runGitTickTest(t *testing.T, dir string, args ...string) string {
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

func setupDryTickRepoFixture(t *testing.T, cloneRoot string) (headSHA, repoDir string) {
	t.Helper()
	seed := filepath.Join(t.TempDir(), "seed")
	runGitTickTest(t, "", "init", "-b", "v2", seed)
	runGitTickTest(t, seed, "config", "user.name", "Test Bot")
	runGitTickTest(t, seed, "config", "user.email", "bot@example.com")
	if err := os.WriteFile(filepath.Join(seed, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatalf("write seed: %v", err)
	}
	runGitTickTest(t, seed, "add", ".")
	runGitTickTest(t, seed, "commit", "-m", "base")

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGitTickTest(t, "", "clone", "--bare", seed, bare)

	prDir := filepath.Join(t.TempDir(), "pr")
	runGitTickTest(t, "", "clone", bare, prDir)
	runGitTickTest(t, prDir, "config", "user.name", "Author")
	runGitTickTest(t, prDir, "config", "user.email", "author@example.org")
	if err := os.WriteFile(filepath.Join(prDir, "app.go"), []byte("package app\n\nfunc Tick() bool { return true }\n"), 0o644); err != nil {
		t.Fatalf("write pr: %v", err)
	}
	runGitTickTest(t, prDir, "add", ".")
	runGitTickTest(t, prDir, "commit", "-m", "tick dry-run change")
	headSHA = runGitTickTest(t, prDir, "rev-parse", "HEAD")
	runGitTickTest(t, prDir, "push", "origin", "HEAD:refs/pull/7/head")

	repoDir = filepath.Join(cloneRoot, "acme", "api")
	runGitTickTest(t, "", "clone", bare, repoDir)
	return headSHA, repoDir
}

func assertNoTickLeak(t *testing.T, rawOut, headSHA string, stripPaths []string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec != "" && strings.Contains(rawOut, sec) {
			t.Fatal("output leaked raw secret")
		}
	}
	scrubbed := rawOut
	if headSHA != "" {
		scrubbed = strings.ReplaceAll(scrubbed, headSHA, "<head_sha>")
	}
	for _, p := range stripPaths {
		if p != "" {
			scrubbed = strings.ReplaceAll(scrubbed, p, "<tmpdir>")
		}
	}
	assertOutputNoSecretLeak(t, scrubbed, secrets...)
}

func TestRunTickDryRunAndSingleRepoAutoSelect(t *testing.T) {
	tmpRoot := t.TempDir()
	cloneRoot := filepath.Join(tmpRoot, "clones")
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)
	headSHA, repoDir := setupDryTickRepoFixture(t, cloneRoot)

	// Poison harness binaries in PATH must never be executed during --dry-run.
	harnessMarker := filepath.Join(tmpRoot, "harness-invoked")
	binDir := filepath.Join(tmpRoot, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	for _, tool := range []string{"claude", "agy"} {
		p := filepath.Join(binDir, tool)
		body := fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 99\n", harnessMarker)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatalf("write poison %s: %v", tool, err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	tok := "gh" + "p_" + strings.Repeat("TickDry77Z", 4)
	t.Setenv("AUTO_REVIEW_TICK_DRY_PAT", tok)

	var mutatingCalls atomic.Int32
	var forceErr atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprintf(w, `{"message":"bad auth %s"}`, tok)
			return
		}
		if r.Method != http.MethodGet && r.URL.Path != "/graphql" {
			mutatingCalls.Add(1)
			t.Errorf("unexpected %s %s during --dry-run", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if forceErr.Load() && r.URL.Path == "/repos/acme/api/issues/7/comments" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w, `{"message":"comments boom %s"}`, tok)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"reviewer-bot","type":"User"}`))
		case "/repos/acme/api/pulls/7":
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"number":7,"title":"Dry tick PR","body":"Closes #14","draft":false,
				"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev","type":"User"},
				"head":{"sha":%q,"ref":"feat/tick-dry"},"base":{"ref":"v2"},"labels":[],"assignees":[]
			}`, headSHA)))
		case "/repos/acme/api/pulls/7/reviews", "/repos/acme/api/pulls/7/comments", "/repos/acme/api/issues/7/comments":
			_, _ = w.Write([]byte(`[]`))
		case "/repos/acme/api/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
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
		case "/repos/acme/api/issues/14":
			_, _ = w.Write([]byte(`{"number":14,"title":"v2 rewrite","body":"Implement M7a.","state":"open","html_url":"https://github.com/acme/api/issues/14"}`))
		default:
			http.NotFound(w, r)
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
      gh-pat: AUTO_REVIEW_TICK_DRY_PAT
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
    base_url: %q
defaults:
  forge: github
  forge_auth: pat
  tracker: github-issues
  model: sonnet
  small_model: haiku
  small_under: 500
  timeout: 600s
repos:
  - repo: acme/api
`, rtDir, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	for _, args := range [][]string{
		{"acme/api", "--pr", "7", "--dry-run", "--vps-secrets", "--config", cfgPath, "--json"},
		{"--pr", "7", "--dry-run", "--vps-secrets", "--config", cfgPath, "--json"},
	} {
		var stdout, stderr bytes.Buffer
		code := cli.RunTick(args, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("RunTick(%v) code=%d out=%q err=%q", args, code, stdout.String(), stderr.String())
		}
		var payload struct {
			OK       bool   `json:"ok"`
			Repo     string `json:"repo"`
			PR       int    `json:"pr"`
			DryRun   bool   `json:"dry_run"`
			HeadSHA  string `json:"head_sha"`
			Model    string `json:"model"`
			Lines    int    `json:"lines"`
			Files    int    `json:"files"`
			TimeoutS int    `json:"timeout_s"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
		}
		if !payload.OK || payload.Repo != "acme/api" || payload.PR != 7 || !payload.DryRun ||
			payload.HeadSHA != headSHA || payload.Model != "haiku" || payload.Lines <= 0 || payload.Files <= 0 || payload.TimeoutS != 600 {
			t.Fatalf("unexpected dry-run payload for %v: %+v", args, payload)
		}
		assertNoTickLeak(t, stdout.String()+stderr.String(), headSHA, []string{filepath.Dir(cfgPath), cloneRoot, tmpRoot}, tok)
	}

	// Text mode without --json.
	var textOut, textErr bytes.Buffer
	if code := cli.RunTick([]string{"acme/api", "--pr", "7", "--dry-run", "--vps-secrets", "--config", cfgPath}, &textOut, &textErr); code != 0 {
		t.Fatalf("RunTick text code=%d out=%q err=%q", code, textOut.String(), textErr.String())
	}
	if !strings.Contains(textOut.String(), "acme/api") || !strings.Contains(textOut.String(), "7") {
		t.Fatalf("unexpected text output: %q", textOut.String())
	}

	if _, err := os.Stat(harnessMarker); !os.IsNotExist(err) {
		t.Fatal("dry-run invoked a review harness binary")
	}
	if mutatingCalls.Load() != 0 {
		t.Fatalf("dry-run made %d mutating GitHub API calls", mutatingCalls.Load())
	}
	if entries, err := os.ReadDir(filepath.Join(repoDir, ".git", "worktrees")); err == nil && len(entries) != 0 {
		t.Fatalf("worktrees left behind after dry-run tick: %v", entries)
	}

	// Verify cmd/auto-review binary wires `tick`.
	binPath := filepath.Join(tmpRoot, "auto-review")
	buildCmd := exec.Command("go", "build", "-o", binPath, "../../cmd/auto-review")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/auto-review failed: %v\n%s", err, out)
	}
	cliCmd := exec.Command(binPath, "tick", "acme/api", "--pr", "7", "--dry-run", "--vps-secrets", "--config", cfgPath, "--json")
	cliOut, err := cliCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("auto-review tick failed: %v\n%s", err, cliOut)
	}
	decoded := decodeJSONObject(t, string(cliOut))
	if ok, _ := decoded["ok"].(bool); !ok {
		t.Fatalf("binary tick --json expected ok=true, got %v", decoded)
	}

	// Upstream error must scrub secret and clean up worktree.
	forceErr.Store(true)
	var errOut, errStderr bytes.Buffer
	code := cli.RunTick([]string{"acme/api", "--pr", "7", "--dry-run", "--vps-secrets", "--config", cfgPath, "--json"}, &errOut, &errStderr)
	assertJSONErrorEnvelope(t, code, errOut.String())
	assertNoTickLeak(t, errOut.String()+errStderr.String(), headSHA, []string{filepath.Dir(cfgPath), cloneRoot, tmpRoot}, tok)
	if entries, err := os.ReadDir(filepath.Join(repoDir, ".git", "worktrees")); err == nil && len(entries) != 0 {
		t.Fatalf("worktree leaked after failing tick: %v", entries)
	}
}

func TestRunTickHelpAndArgErrors(t *testing.T) {
	var helpOut, helpErr bytes.Buffer
	if code := cli.RunTick([]string{"--help"}, &helpOut, &helpErr); code != 0 || !strings.Contains(helpOut.String(), "tick") {
		t.Fatalf("tick --help failed: code=%d out=%q err=%q", code, helpOut.String(), helpErr.String())
	}

	dir := t.TempDir()
	twoRepoCfg := filepath.Join(dir, "two.yaml")
	if err := os.WriteFile(twoRepoCfg, []byte("version: 2\nrepos:\n  - repo: acme/api\n  - repo: example/lib\n"), 0o600); err != nil {
		t.Fatalf("write twoRepoCfg: %v", err)
	}
	zeroRepoCfg := filepath.Join(dir, "zero.yaml")
	if err := os.WriteFile(zeroRepoCfg, []byte("version: 2\n"), 0o600); err != nil {
		t.Fatalf("write zeroRepoCfg: %v", err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{"ambiguous_two_repos_no_positional", []string{"--pr", "7", "--dry-run", "--config", twoRepoCfg, "--json"}},
		{"zero_repos_no_positional", []string{"--pr", "7", "--dry-run", "--config", zeroRepoCfg, "--json"}},
		{"invalid_pr_zero", []string{"acme/api", "--pr", "0", "--dry-run", "--config", twoRepoCfg, "--json"}},
		{"invalid_pr_non_numeric", []string{"acme/api", "--pr", "abc", "--dry-run", "--config", twoRepoCfg, "--json"}},
		{"invalid_repo_slug", []string{"acme/api?x=1", "--pr", "7", "--dry-run", "--config", twoRepoCfg, "--json"}},
		{"unknown_flag", []string{"acme/api", "--pr", "7", "--dry-run", "--bogus", "--config", twoRepoCfg, "--json"}},
		{"missing_explicit_config", []string{"acme/api", "--pr", "7", "--dry-run", "--config", filepath.Join(dir, "missing.yaml"), "--json"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.RunTick(tc.args, &stdout, &stderr)
			assertJSONErrorEnvelope(t, code, stdout.String())
		})
	}
}
