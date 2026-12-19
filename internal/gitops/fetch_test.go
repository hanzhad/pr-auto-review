package gitops_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/gitops"
)

func initForkPRBareFixture(t *testing.T) (bareDir, baseSHA, forkHeadSHA string) {
	t.Helper()
	seedDir := filepath.Join(t.TempDir(), "seed")
	runGit(t, "", "init", "-b", "v2", seedDir)
	runGit(t, seedDir, "config", "user.name", "Test Bot")
	runGit(t, seedDir, "config", "user.email", "bot@example.com")

	files := map[string]string{
		".gitattributes": "gen/*.ts linguist-generated\nthird/*.js linguist-vendored\n",
		"src/app.go":     "package app\n\nfunc Name() string { return \"base\" }\n",
		"old.txt":        "rename me cleanly\nline two\nline three\n",
		"gen/client.ts":  "// base generated\n",
		"third/lib.js":   "// base vendored\n",
	}
	for rel, body := range files {
		full := filepath.Join(seedDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runGit(t, seedDir, "add", ".")
	runGit(t, seedDir, "commit", "-m", "base v2")
	baseSHA = runGit(t, seedDir, "rev-parse", "HEAD")

	bareDir = filepath.Join(t.TempDir(), "origin.git")
	runGit(t, "", "clone", "--bare", seedDir, bareDir)

	// Simulate a fork PR commit pushed only to refs/pull/7/head (not refs/heads/*).
	forkDir := filepath.Join(t.TempDir(), "fork")
	runGit(t, "", "clone", bareDir, forkDir)
	runGit(t, forkDir, "config", "user.name", "Fork Contributor")
	runGit(t, forkDir, "config", "user.email", "fork@example.org")
	runGit(t, forkDir, "checkout", "-b", "fork-topic")

	updates := map[string]string{
		"src/app.go":    "package app\n\nfunc Name() string { return \"fork-pr\" }\n",
		"gen/client.ts": "// regenerated client\n",
		"third/lib.js":  "// updated vendored\n",
	}
	for rel, body := range updates {
		if err := os.WriteFile(filepath.Join(forkDir, rel), []byte(body), 0o644); err != nil {
			t.Fatalf("write fork %s: %v", rel, err)
		}
	}
	runGit(t, forkDir, "mv", "old.txt", "renamed.txt")
	runGit(t, forkDir, "add", "-A")
	runGit(t, forkDir, "commit", "-m", "fork pr change")
	forkHeadSHA = runGit(t, forkDir, "rev-parse", "HEAD")
	runGit(t, forkDir, "push", "origin", "HEAD:refs/pull/7/head")
	return bareDir, baseSHA, forkHeadSHA
}

func TestFetchPRWithAskPassAndForkRef(t *testing.T) {
	bareDir, baseSHA, forkHeadSHA := initForkPRBareFixture(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("LookPath git: %v", err)
	}
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	probeDir := t.TempDir()
	envOut := filepath.Join(probeDir, "fetch-env.txt")
	fd3Out := filepath.Join(probeDir, "fetch-fd3.txt")
	wrapDir := filepath.Join(probeDir, "bin")
	if err := os.MkdirAll(wrapDir, 0o755); err != nil {
		t.Fatalf("mkdir wrapDir: %v", err)
	}
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" fetch "*)
    env > %q
    cat <&3 > %q
    ;;
esac
exec %q "$@"
`, envOut, fd3Out, realGit)
	if err := os.WriteFile(filepath.Join(wrapDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}

	t.Setenv("GH_TOKEN", "leak-parent-gh-token")
	t.Setenv("GITHUB_TOKEN", "leak-parent-github-token")
	t.Setenv("PATH", wrapDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cloneRoot := filepath.Join(t.TempDir(), "clones")
	const tok = "tok-m7a-fetch-askpass"
	repoDir, err := gitops.Clone(context.Background(), gitops.CloneOptions{
		CloneRoot: cloneRoot,
		Repo:      "acme/api",
		RemoteURL: bareDir,
		Token:     tok,
	})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}

	if err := gitops.FetchPR(context.Background(), gitops.FetchPROptions{
		RepoDir: repoDir,
		PR:      7,
		BaseRef: "v2",
		Token:   tok,
	}); err != nil {
		t.Fatalf("FetchPR: %v", err)
	}

	if got := runGit(t, repoDir, "rev-parse", "refs/remotes/origin/v2"); got != baseSHA {
		t.Fatalf("origin/v2 = %q, want %q", got, baseSHA)
	}
	if got := runGit(t, repoDir, "rev-parse", "refs/review/pr-7"); got != forkHeadSHA {
		t.Fatalf("refs/review/pr-7 = %q, want %q", got, forkHeadSHA)
	}

	envBytes, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read fetch env: %v", err)
	}
	envText := string(envBytes)
	for _, forbidden := range []string{"GH_TOKEN=", "GITHUB_TOKEN="} {
		if strings.Contains(envText, forbidden) {
			t.Fatalf("fetch env leaked %q", forbidden)
		}
	}
	for _, req := range []string{"AUTO_REVIEW_ASKPASS_FD=3", "GIT_ASKPASS=" + exePath, "GIT_TERMINAL_PROMPT=0"} {
		if !strings.Contains(envText, req) {
			t.Fatalf("fetch env missing %q:\n%s", req, envText)
		}
	}
	fd3Bytes, err := os.ReadFile(fd3Out)
	if err != nil {
		t.Fatalf("read fetch fd3: %v", err)
	}
	if string(fd3Bytes) != tok {
		t.Fatalf("fetch fd3 = %q, want %q", string(fd3Bytes), tok)
	}

	// Validation & error token scrubbing.
	for _, bad := range []gitops.FetchPROptions{
		{RepoDir: repoDir, PR: 0, BaseRef: "v2", Token: tok},
		{RepoDir: repoDir, PR: 7, BaseRef: "", Token: tok},
		{RepoDir: repoDir, PR: 99, BaseRef: "v2", Token: tok},
	} {
		err := gitops.FetchPR(context.Background(), bad)
		if err == nil {
			t.Fatalf("FetchPR(%+v) expected error", bad)
		}
		if strings.Contains(err.Error(), tok) {
			t.Fatalf("FetchPR error leaked token: %v", err)
		}
	}
}

func TestWorktreeAddPatchAttributesAndRemove(t *testing.T) {
	bareDir, _, forkHeadSHA := initForkPRBareFixture(t)
	ctx := context.Background()
	repoDir, err := gitops.Clone(ctx, gitops.CloneOptions{
		CloneRoot: filepath.Join(t.TempDir(), "clones"),
		Repo:      "acme/api",
		RemoteURL: bareDir,
		Token:     "tok-m7a-wt",
	})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if err := gitops.FetchPR(ctx, gitops.FetchPROptions{
		RepoDir: repoDir,
		PR:      7,
		BaseRef: "v2",
		Token:   "tok-m7a-wt",
	}); err != nil {
		t.Fatalf("FetchPR: %v", err)
	}

	// Mismatched HeadSHA must fail and leave no dangling worktree.
	badWT := filepath.Join(t.TempDir(), "bad-wt")
	if _, err := gitops.WorktreeAdd(ctx, gitops.WorktreeAddOptions{
		RepoDir:         repoDir,
		WorktreeDir:     badWT,
		PR:              7,
		ExpectedHeadSHA: "0000000000000000000000000000000000000000",
	}); err == nil {
		t.Fatal("WorktreeAdd expected error on ExpectedHeadSHA mismatch")
	}
	if entries, err := os.ReadDir(filepath.Join(repoDir, ".git", "worktrees")); err == nil && len(entries) != 0 {
		t.Fatalf("expected no lingering worktrees after failed add, got %v", entries)
	}

	wtDir := filepath.Join(t.TempDir(), "wt-7")
	gotWT, err := gitops.WorktreeAdd(ctx, gitops.WorktreeAddOptions{
		RepoDir:         repoDir,
		WorktreeDir:     wtDir,
		PR:              7,
		ExpectedHeadSHA: forkHeadSHA,
	})
	if err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	if gotWT != wtDir {
		t.Fatalf("WorktreeAdd path = %q, want %q", gotWT, wtDir)
	}
	if head := runGit(t, wtDir, "rev-parse", "HEAD"); head != forkHeadSHA {
		t.Fatalf("worktree HEAD = %q, want %q", head, forkHeadSHA)
	}
	if out, err := exec.Command("git", "-C", wtDir, "symbolic-ref", "-q", "HEAD").CombinedOutput(); err == nil {
		t.Fatalf("expected detached HEAD in worktree, got %q", string(out))
	}

	patch, err := gitops.PatchAgainst(ctx, wtDir, "v2")
	if err != nil {
		t.Fatalf("PatchAgainst: %v", err)
	}
	for _, want := range []string{"diff --git a/src/app.go b/src/app.go", "rename from old.txt", "rename to renamed.txt"} {
		if !strings.Contains(patch, want) {
			t.Fatalf("PatchAgainst missing %q:\n%s", want, patch)
		}
	}

	paths := []string{"src/app.go", "gen/client.ts", "third/lib.js"}
	genAttrs, err := gitops.AttributesSet(ctx, repoDir, "v2", "linguist-generated", paths)
	if err != nil {
		t.Fatalf("AttributesSet(linguist-generated): %v", err)
	}
	if !slices.Equal(genAttrs, []string{"gen/client.ts"}) {
		t.Fatalf("linguist-generated = %v, want [gen/client.ts]", genAttrs)
	}
	vendAttrs, err := gitops.AttributesSet(ctx, repoDir, "v2", "linguist-vendored", paths)
	if err != nil {
		t.Fatalf("AttributesSet(linguist-vendored): %v", err)
	}
	if !slices.Equal(vendAttrs, []string{"third/lib.js"}) {
		t.Fatalf("linguist-vendored = %v, want [third/lib.js]", vendAttrs)
	}
	if _, err := gitops.AttributesSet(ctx, repoDir, "no-such-base", "linguist-generated", paths); err == nil {
		t.Fatal("AttributesSet expected error for missing base ref")
	}

	if err := gitops.WorktreeRemove(ctx, repoDir, wtDir); err != nil {
		t.Fatalf("WorktreeRemove: %v", err)
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Fatalf("expected worktree directory removed, stat err=%v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(repoDir, ".git", "worktrees")); err == nil && len(entries) != 0 {
		t.Fatalf("expected clean .git/worktrees after remove, got %v", entries)
	}
	if err := gitops.WorktreeRemove(ctx, repoDir, wtDir); err != nil {
		t.Fatalf("idempotent WorktreeRemove failed: %v", err)
	}
}
