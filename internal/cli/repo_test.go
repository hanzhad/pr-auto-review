package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/config"
)

func decodeJSONObject(t *testing.T, raw string) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("invalid JSON %q: %v", raw, err)
	}
	return payload
}

func assertJSONErrorEnvelope(t *testing.T, exitCode int, stdout string) {
	t.Helper()
	if exitCode == 0 {
		t.Fatalf("expected non-zero exit code, got 0 (stdout=%q)", stdout)
	}
	payload := decodeJSONObject(t, stdout)
	ok, exists := payload["ok"].(bool)
	if !exists || ok {
		t.Fatalf("expected ok=false in JSON error envelope, got %v", payload)
	}
	errMsg, _ := payload["error"].(string)
	if strings.TrimSpace(errMsg) == "" {
		t.Fatalf("expected non-empty error string in JSON envelope, got %v", payload)
	}
}

func TestRepoAddAllFlagsAndUpdate(t *testing.T) {
	dir := t.TempDir()
	newPath := filepath.Join(dir, "fresh", "config.yaml")

	// Creating a minimal config when target file does not exist.
	var stdout, stderr bytes.Buffer
	code := cli.RunRepo([]string{
		"add", "acme/api", "--no-verify", "--config", newPath, "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo add fresh failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	res := decodeJSONObject(t, stdout.String())
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("expected ok=true, got %v", res)
	}

	// Duplicate without --update fails with JSON error envelope.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{
		"add", "acme/api", "--no-verify", "--config", newPath, "--json",
	}, &stdout, &stderr)
	assertJSONErrorEnvelope(t, code, stdout.String())

	// Seed auth profiles so full adapter/auth flag combinations pass strict validation.
	fullPath := filepath.Join(dir, "full.yaml")
	seed := `version: 2
auth:
  gh-app:
    kind: github-app
    app_id: 10
    installation_id: 20
    private_key_secret: gh-app-key
  lin-key:
    kind: linear
    token_secret: linear-token
  agy-auth:
    kind: agy
`
	if err := os.WriteFile(fullPath, []byte(seed), 0o600); err != nil {
		t.Fatalf("write seed config: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{
		"add", "acme/webapp",
		"--all",
		"--self-review",
		"--skip-bots",
		"--model", "pro",
		"--forge", "github",
		"--forge-auth", "gh-app",
		"--tracker", "linear",
		"--tracker-auth", "lin-key",
		"--harness", "agy",
		"--harness-auth", "agy-auth",
		"--no-verify",
		"--config", fullPath,
		"--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo add with all flags failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	res = decodeJSONObject(t, stdout.String())
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("expected ok=true, got %v", res)
	}

	cfg, err := config.Load(fullPath)
	if err != nil {
		t.Fatalf("load updated config: %v", err)
	}
	if len(cfg.Repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(cfg.Repos))
	}
	got := cfg.Repos[0]
	if got.Repo != "acme/webapp" || got.Model != "pro" ||
		got.Forge != "github" || got.ForgeAuth != "gh-app" ||
		got.Tracker != "linear" || got.TrackerAuth != "lin-key" ||
		got.Harness != "agy" || got.HarnessAuth != "agy-auth" {
		t.Fatalf("unexpected repo fields: %+v", got)
	}
	if got.ReviewAll == nil || !*got.ReviewAll ||
		got.SelfReview == nil || !*got.SelfReview ||
		got.SkipBots == nil || !*got.SkipBots {
		t.Fatalf("expected ReviewAll/SelfReview/SkipBots all true, got %+v", got)
	}

	// Update existing repo with --update and flag-before-positional order.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{
		"add", "--config", fullPath, "--update", "--no-verify", "--model", "flash", "--json", "acme/webapp",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo add --update failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	cfg, err = config.Load(fullPath)
	if err != nil {
		t.Fatalf("reload config after --update: %v", err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].Model != "flash" {
		t.Fatalf("expected updated model flash, got %+v", cfg.Repos)
	}
}

func TestRepoPauseResumeAndList(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	for _, repo := range []string{"acme/api", "example/service"} {
		var stdout, stderr bytes.Buffer
		if code := cli.RunRepo([]string{"add", repo, "--no-verify", "--config", path, "--json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("seed repo add %s failed: %s %s", repo, stdout.String(), stderr.String())
		}
	}

	var stdout, stderr bytes.Buffer
	code := cli.RunRepo([]string{"pause", "acme/api", "--reason", "release freeze", "--config", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo pause failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	pauseOut := decodeJSONObject(t, stdout.String())
	if ok, _ := pauseOut["ok"].(bool); !ok {
		t.Fatalf("repo pause expected ok=true, got %v", pauseOut)
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{"list", "--config", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo list --json failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	var listPayload struct {
		OK    bool `json:"ok"`
		Repos []struct {
			Repo         string `json:"repo"`
			Paused       bool   `json:"paused"`
			PausedReason string `json:"paused_reason"`
		} `json:"repos"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &listPayload); err != nil {
		t.Fatalf("decode repo list JSON: %v (raw=%q)", err, stdout.String())
	}
	if !listPayload.OK || len(listPayload.Repos) != 2 {
		t.Fatalf("unexpected repo list payload: %+v", listPayload)
	}
	if listPayload.Repos[0].Repo != "acme/api" || !listPayload.Repos[0].Paused || listPayload.Repos[0].PausedReason != "release freeze" {
		t.Fatalf("unexpected paused repo entry: %+v", listPayload.Repos[0])
	}

	// Resume clears paused and reason.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{"resume", "acme/api", "--config", path, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo resume failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load after resume: %v", err)
	}
	if cfg.Repos[0].Paused || cfg.Repos[0].PausedReason != "" {
		t.Fatalf("expected resumed repo with cleared reason, got %+v", cfg.Repos[0])
	}

	// Human-readable list without --json.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{"list", "--config", path}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo list text failed (code=%d stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "acme/api") || !strings.Contains(stdout.String(), "example/service") {
		t.Fatalf("repo list text missing repos: %q", stdout.String())
	}
}

func TestRepoCLIJSONErrorEnvelopes(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(existing, []byte("version: 2\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	missing := filepath.Join(dir, "does-not-exist.yaml")

	cases := []struct {
		name string
		args []string
	}{
		{"missing-subcommand", []string{"--json"}},
		{"unknown-subcommand", []string{"unknown", "--json"}},
		{"add-missing-repo-arg", []string{"add", "--config", existing, "--no-verify", "--json"}},
		{"add-invalid-repo-slug", []string{"add", "bad-slug", "--config", existing, "--no-verify", "--json"}},
		{"add-unknown-flag", []string{"add", "acme/api", "--no-such-flag", "--config", existing, "--json"}},
		{"pause-missing-repo", []string{"pause", "acme/unknown", "--config", existing, "--json"}},
		{"resume-missing-repo", []string{"resume", "acme/unknown", "--config", existing, "--json"}},
		{"list-explicit-missing-config", []string{"list", "--config", missing, "--json"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.RunRepo(tc.args, &stdout, &stderr)
			assertJSONErrorEnvelope(t, code, stdout.String())
		})
	}
}

func TestRepoAddBoolFalseOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	var stdout, stderr bytes.Buffer
	code := cli.RunRepo([]string{
		"add", "acme/api", "--all", "--self-review", "--skip-bots", "--no-verify", "--config", path, "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("seed repo add failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{
		"add", "acme/api", "--update", "--all=false", "--config", path, "--json=true",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo add --all=false failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	res := decodeJSONObject(t, stdout.String())
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("expected ok=true with --json=true, got %v (stdout=%q)", res, stdout.String())
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config after --all=false: %v", err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].ReviewAll == nil || *cfg.Repos[0].ReviewAll {
		t.Fatalf("expected ReviewAll=*false, got %+v", cfg.Repos)
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.RunRepo([]string{
		"add", "acme/api", "--update", "--self-review=false", "--skip-bots=false", "--config", path, "--json=true",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repo add --self-review=false --skip-bots=false failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	res = decodeJSONObject(t, stdout.String())
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("expected ok=true with --json=true, got %v (stdout=%q)", res, stdout.String())
	}
	cfg, err = config.Load(path)
	if err != nil {
		t.Fatalf("load config after --self-review=false --skip-bots=false: %v", err)
	}
	if len(cfg.Repos) != 1 ||
		cfg.Repos[0].SelfReview == nil || *cfg.Repos[0].SelfReview ||
		cfg.Repos[0].SkipBots == nil || *cfg.Repos[0].SkipBots {
		t.Fatalf("expected SelfReview=*false and SkipBots=*false, got %+v", cfg.Repos)
	}
}

func runGitCLI(t *testing.T, dir string, args ...string) string {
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

func TestRepoAddGitOpsVerification(t *testing.T) {
	t.Run("ensures_clone_root_scrubs_and_prunes_existing_clone", func(t *testing.T) {
		cloneRoot := filepath.Join(t.TempDir(), "clones")
		t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)

		repoDir := filepath.Join(cloneRoot, "acme", "api")
		runGitCLI(t, "", "init", "-b", "main", repoDir)
		runGitCLI(t, repoDir, "config", "user.name", "Test Bot")
		runGitCLI(t, repoDir, "config", "user.email", "bot@example.com")
		if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hi\n"), 0o644); err != nil {
			t.Fatalf("write README: %v", err)
		}
		runGitCLI(t, repoDir, "add", "README.md")
		runGitCLI(t, repoDir, "commit", "-m", "initial")

		// Add legacy userinfo remote URL and stale worktree.
		legacyURL := "https://" + "legacyuser:legacypass" + "@example.com/acme/api.git"
		runGitCLI(t, repoDir, "remote", "add", "origin", legacyURL)
		staleWT := filepath.Join(t.TempDir(), "stale-wt")
		runGitCLI(t, repoDir, "worktree", "add", staleWT, "-b", "stale-branch")
		if err := os.RemoveAll(staleWT); err != nil {
			t.Fatalf("RemoveAll staleWT: %v", err)
		}

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		var stdout, stderr bytes.Buffer
		code := cli.RunRepo([]string{
			"add", "acme/api", "--config", cfgPath, "--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("repo add verification failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		res := decodeJSONObject(t, stdout.String())
		if ok, _ := res["ok"].(bool); !ok {
			t.Fatalf("expected ok=true, got %v", res)
		}

		info, err := os.Lstat(cloneRoot)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("expected cloneRoot 0700, got %v (err=%v)", info.Mode().Perm(), err)
		}
		if gotURL := runGitCLI(t, repoDir, "remote", "get-url", "origin"); gotURL != "https://example.com/acme/api.git" {
			t.Fatalf("expected scrubbed origin URL, got %q", gotURL)
		}
		if entries, err := os.ReadDir(filepath.Join(repoDir, ".git", "worktrees")); err == nil && len(entries) != 0 {
			t.Fatalf("expected stale worktrees pruned, found %v", entries)
		}
	})

	t.Run("rejects_symlink_clone_root_unless_no_verify", func(t *testing.T) {
		target := t.TempDir()
		link := filepath.Join(t.TempDir(), "clone-link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		t.Setenv("AUTO_REVIEW_CLONE_ROOT", link)
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")

		var stdout, stderr bytes.Buffer
		code := cli.RunRepo([]string{
			"add", "acme/api", "--config", cfgPath, "--json",
		}, &stdout, &stderr)
		assertJSONErrorEnvelope(t, code, stdout.String())

		stdout.Reset()
		stderr.Reset()
		code = cli.RunRepo([]string{
			"add", "acme/api", "--no-verify", "--config", cfgPath, "--json",
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected --no-verify to bypass clone root check, got code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	})

	t.Run("rejects_git_symlink_in_existing_clone", func(t *testing.T) {
		cloneRoot := filepath.Join(t.TempDir(), "clones")
		t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)
		repoDir := filepath.Join(cloneRoot, "acme", "api")
		if err := os.MkdirAll(repoDir, 0o700); err != nil {
			t.Fatalf("MkdirAll repoDir: %v", err)
		}
		if err := os.Symlink(t.TempDir(), filepath.Join(repoDir, ".git")); err != nil {
			t.Fatalf("Symlink .git: %v", err)
		}

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		var stdout, stderr bytes.Buffer
		code := cli.RunRepo([]string{
			"add", "acme/api", "--config", cfgPath, "--json",
		}, &stdout, &stderr)
		assertJSONErrorEnvelope(t, code, stdout.String())
	})
}

func TestRepoErrorScrubsUserinfo(t *testing.T) {
	const leak = "leakme_cli_9876"
	badURL := "https://" + "user:" + leak + "@example.com/repo.git"
	for _, wantJSON := range []bool{false, true} {
		args := []string{"bad-" + badURL}
		if wantJSON {
			args = append(args, "--json")
		}
		var stdout, stderr bytes.Buffer
		if code := cli.RunRepo(args, &stdout, &stderr); code == 0 {
			t.Fatalf("expected non-zero exit code (json=%v)", wantJSON)
		}
		combined := stdout.String() + stderr.String()
		if strings.Contains(combined, leak) {
			t.Fatalf("RunRepo leaked userinfo (json=%v): %q", wantJSON, combined)
		}
		if !strings.Contains(combined, "[REDACTED]") {
			t.Fatalf("RunRepo missing [REDACTED] (json=%v): %q", wantJSON, combined)
		}
	}
}
