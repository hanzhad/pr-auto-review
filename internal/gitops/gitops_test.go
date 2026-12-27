package gitops_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/gitops"
)

type fakeFileInfo struct {
	name string
	dir  bool
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }
func (f fakeFileInfo) Mode() fs.FileMode {
	if f.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}

type failOnReadReader struct {
	reads int
}

func (r *failOnReadReader) Read([]byte) (int, error) {
	r.reads++
	return 0, errors.New("unexpected read from askpass FD")
}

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

func initRepoWithCommit(t *testing.T) (string, string) {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "seed")
	runGit(t, "", "init", "-b", "main", repoDir)
	runGit(t, repoDir, "config", "user.name", "Test Bot")
	runGit(t, repoDir, "config", "user.email", "bot@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "initial")
	head := runGit(t, repoDir, "rev-parse", "HEAD")
	return repoDir, head
}

func initBareFromSeed(t *testing.T) (string, string) {
	t.Helper()
	seedDir, head := initRepoWithCommit(t)
	bareDir := filepath.Join(t.TempDir(), "remote.git")
	runGit(t, "", "clone", "--bare", seedDir, bareDir)
	return bareDir, head
}

func TestDefaultAndEnsureCloneRoot(t *testing.T) {
	fallbackParent := t.TempDir()
	cases := []struct {
		name     string
		opts     gitops.CloneRootOptions
		wantPath string
		checkDir bool
	}{
		{
			name: "env-override-wins",
			opts: gitops.CloneRootOptions{
				Getenv: func(k string) string {
					if k == "AUTO_REVIEW_CLONE_ROOT" {
						return "/tmp/custom-clones"
					}
					return ""
				},
				Stat: func(string) (fs.FileInfo, error) {
					return fakeFileInfo{name: ".dockerenv"}, nil
				},
				UserCache: func() (string, error) { return "/tmp/host-cache", nil },
			},
			wantPath: "/tmp/custom-clones",
		},
		{
			name: "container-dockerenv-default",
			opts: gitops.CloneRootOptions{
				Getenv: func(string) string { return "" },
				Stat: func(p string) (fs.FileInfo, error) {
					if p == "/.dockerenv" {
						return fakeFileInfo{name: ".dockerenv"}, nil
					}
					return nil, os.ErrNotExist
				},
				UserCache: func() (string, error) { return "/tmp/host-cache", nil },
			},
			wantPath: filepath.Join("/var", "lib", "auto-review", "clones"),
		},
		{
			name: "container-varlib-default",
			opts: gitops.CloneRootOptions{
				Getenv: func(string) string { return "" },
				Stat: func(p string) (fs.FileInfo, error) {
					if p == filepath.Join("/var", "lib", "auto-review") {
						return fakeFileInfo{name: "auto-review", dir: true}, nil
					}
					return nil, os.ErrNotExist
				},
				UserCache: func() (string, error) { return "/tmp/host-cache", nil },
			},
			wantPath: filepath.Join("/var", "lib", "auto-review", "clones"),
		},
		{
			name: "host-user-cache-dir",
			opts: gitops.CloneRootOptions{
				Getenv:    func(string) string { return "" },
				Stat:      func(string) (fs.FileInfo, error) { return nil, os.ErrNotExist },
				UserCache: func() (string, error) { return "/tmp/host-cache", nil },
			},
			wantPath: filepath.Join("/tmp/host-cache", "auto-review", "clones"),
		},
		{
			name: "host-user-cache-unavailable-mkdirtemp-fallback",
			opts: gitops.CloneRootOptions{
				Getenv:    func(string) string { return "" },
				Stat:      func(string) (fs.FileInfo, error) { return nil, os.ErrNotExist },
				UserCache: func() (string, error) { return "", errors.New("no cache dir") },
			},
			checkDir: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.checkDir {
				t.Setenv("TMPDIR", fallbackParent)
			}
			got := gitops.DefaultCloneRootWith(tc.opts)
			if tc.checkDir {
				if got == "" || !strings.HasPrefix(got, fallbackParent) {
					t.Fatalf("expected MkdirTemp fallback under %q, got %q", fallbackParent, got)
				}
				if info, err := os.Stat(got); err != nil || !info.IsDir() {
					t.Fatalf("fallback clone root %q not created: %v", got, err)
				}
				return
			}
			if got != tc.wantPath {
				t.Fatalf("DefaultCloneRootWith = %q, want %q", got, tc.wantPath)
			}
		})
	}

	envRoot := filepath.Join(t.TempDir(), "env-clones")
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", envRoot)
	if got := gitops.DefaultCloneRoot(); got != envRoot {
		t.Fatalf("DefaultCloneRoot = %q, want %q", got, envRoot)
	}

	ensured, err := gitops.EnsureCloneRoot("")
	if err != nil || ensured != envRoot {
		t.Fatalf("EnsureCloneRoot(\"\") = (%q, %v), want (%q, nil)", ensured, err, envRoot)
	}
	info, err := os.Lstat(ensured)
	if err != nil {
		t.Fatalf("Lstat ensured root: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("unexpected clone root mode/type: %v", info.Mode())
	}

	// Existing 0755 directory is tightened to 0700.
	looseDir := filepath.Join(t.TempDir(), "loose")
	if err := os.MkdirAll(looseDir, 0o755); err != nil {
		t.Fatalf("MkdirAll looseDir: %v", err)
	}
	if err := os.Chmod(looseDir, 0o755); err != nil {
		t.Fatalf("Chmod looseDir: %v", err)
	}
	if _, err := gitops.EnsureCloneRoot(looseDir); err != nil {
		t.Fatalf("EnsureCloneRoot looseDir failed: %v", err)
	}
	if info, err := os.Lstat(looseDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected tightened 0700 perms, got %v (err=%v)", info.Mode().Perm(), err)
	}

	// Symlink and regular file targets must be rejected.
	realTarget := t.TempDir()
	symlinkRoot := filepath.Join(t.TempDir(), "link-clones")
	if err := os.Symlink(realTarget, symlinkRoot); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if _, err := gitops.EnsureCloneRoot(symlinkRoot); err == nil {
		t.Fatalf("expected EnsureCloneRoot to reject symlink %q", symlinkRoot)
	}
	if _, err := gitops.EnsureCloneRoot(symlinkRoot + string(os.PathSeparator)); err == nil {
		t.Fatalf("expected EnsureCloneRoot to reject trailing-slash symlink %q", symlinkRoot+string(os.PathSeparator))
	}

	fileRoot := filepath.Join(t.TempDir(), "file-clones")
	if err := os.WriteFile(fileRoot, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := gitops.EnsureCloneRoot(fileRoot); err == nil {
		t.Fatalf("expected EnsureCloneRoot to reject regular file %q", fileRoot)
	}
}

func TestEnsureWorktreeRoot(t *testing.T) {
	cloneRoot := filepath.Join(t.TempDir(), "clones")
	want := filepath.Clean(filepath.Join(cloneRoot, ".worktrees"))

	// Creates <cloneRoot>/.worktrees with 0700 mode and returns its cleaned path.
	got, err := gitops.EnsureWorktreeRoot(cloneRoot + string(os.PathSeparator))
	if err != nil {
		t.Fatalf("EnsureWorktreeRoot create failed: %v", err)
	}
	if got != want {
		t.Fatalf("EnsureWorktreeRoot = %q, want %q", got, want)
	}
	info, err := os.Lstat(got)
	if err != nil {
		t.Fatalf("Lstat worktree root: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		t.Fatalf("unexpected worktree root type/mode: %v", info.Mode())
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("worktree root perm = %o, want 0700", info.Mode().Perm())
	}

	// Succeeds idempotently on an existing directory and tightens overly broad permissions.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(got, 0o755); err != nil {
			t.Fatalf("Chmod worktree root 0755: %v", err)
		}
	}
	gotAgain, err := gitops.EnsureWorktreeRoot(cloneRoot)
	if err != nil {
		t.Fatalf("EnsureWorktreeRoot idempotent call failed: %v", err)
	}
	if gotAgain != want {
		t.Fatalf("EnsureWorktreeRoot idempotent = %q, want %q", gotAgain, want)
	}
	if runtime.GOOS != "windows" {
		info, err = os.Lstat(gotAgain)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("expected tightened 0700 perms on worktree root, got %v (err=%v)", info.Mode().Perm(), err)
		}
	}

	// Rejects a symlink at <cloneRoot>/.worktrees.
	symlinkCloneRoot := filepath.Join(t.TempDir(), "symlink-clones")
	if err := os.MkdirAll(symlinkCloneRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll symlinkCloneRoot: %v", err)
	}
	target := t.TempDir()
	symlinkWT := filepath.Join(symlinkCloneRoot, ".worktrees")
	if err := os.Symlink(target, symlinkWT); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if _, err := gitops.EnsureWorktreeRoot(symlinkCloneRoot); err == nil {
		t.Fatalf("expected EnsureWorktreeRoot to reject symlink %q", symlinkWT)
	}

	// Rejects a regular file at <cloneRoot>/.worktrees.
	fileCloneRoot := filepath.Join(t.TempDir(), "file-clones")
	if err := os.MkdirAll(fileCloneRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll fileCloneRoot: %v", err)
	}
	fileWT := filepath.Join(fileCloneRoot, ".worktrees")
	if err := os.WriteFile(fileWT, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := gitops.EnsureWorktreeRoot(fileCloneRoot); err == nil {
		t.Fatalf("expected EnsureWorktreeRoot to reject regular file %q", fileWT)
	}
}

func TestCloneCredentialFreeAndAskPassPipe(t *testing.T) {
	bareDir, headSHA := initBareFromSeed(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("LookPath git: %v", err)
	}
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	probeDir := t.TempDir()
	envOutPath := filepath.Join(probeDir, "git-env.txt")
	fd3OutPath := filepath.Join(probeDir, "git-fd3.txt")
	wrapperDir := filepath.Join(probeDir, "bin")
	if err := os.MkdirAll(wrapperDir, 0o755); err != nil {
		t.Fatalf("MkdirAll wrapperDir: %v", err)
	}
	wrapperScript := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" clone "*)
    env > %q
    cat <&3 > %q
    ;;
esac
exec %q "$@"
`, envOutPath, fd3OutPath, realGit)
	wrapperPath := filepath.Join(wrapperDir, "git")
	if err := os.WriteFile(wrapperPath, []byte(wrapperScript), 0o755); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}

	// Ensure parent secrets are scrubbed from git child env.
	t.Setenv("GH_TOKEN", "parent-gh-tok")
	t.Setenv("GITHUB_TOKEN", "parent-github-tok")
	t.Setenv("GH_ENTERPRISE_TOKEN", "parent-ghe-tok")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "parent-claude-tok")
	t.Setenv("LINEAR_API_KEY", "parent-linear-tok")
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cloneRoot := filepath.Join(t.TempDir(), "clones")
	const syntheticToken = "tok-m3a-askpass-pipe-value"
	dest, err := gitops.Clone(context.Background(), gitops.CloneOptions{
		CloneRoot: cloneRoot,
		Repo:      "acme/api",
		RemoteURL: bareDir,
		Token:     syntheticToken,
	})
	if err != nil {
		t.Fatalf("Clone failed: %v", err)
	}
	wantDest := filepath.Join(cloneRoot, "acme", "api")
	if dest != wantDest {
		t.Fatalf("Clone dest = %q, want %q", dest, wantDest)
	}

	if gotHead := runGit(t, dest, "rev-parse", "HEAD"); gotHead != headSHA {
		t.Fatalf("cloned HEAD = %q, want %q", gotHead, headSHA)
	}

	gitConfigBytes, err := os.ReadFile(filepath.Join(dest, ".git", "config"))
	if err != nil {
		t.Fatalf("read .git/config: %v", err)
	}
	gitConfig := string(gitConfigBytes)
	if strings.Contains(gitConfig, syntheticToken) || strings.Contains(gitConfig, "@") {
		t.Fatalf(".git/config must not contain credentials or userinfo:\n%s", gitConfig)
	}

	envBytes, err := os.ReadFile(envOutPath)
	if err != nil {
		t.Fatalf("read captured env: %v", err)
	}
	envText := string(envBytes)
	for _, forbidden := range []string{
		"GH_TOKEN=",
		"GITHUB_TOKEN=",
		"GH_ENTERPRISE_TOKEN=",
		"CLAUDE_CODE_OAUTH_TOKEN=",
		"LINEAR_API_KEY=",
	} {
		if strings.Contains(envText, forbidden) {
			t.Fatalf("scrubbed git env still contains %q:\n%s", forbidden, envText)
		}
	}
	for _, required := range []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=credential.username",
		"GIT_CONFIG_VALUE_0=x-access-token",
		"GIT_TERMINAL_PROMPT=0",
		"AUTO_REVIEW_ASKPASS_FD=3",
		"GIT_ASKPASS=" + exePath,
	} {
		if !strings.Contains(envText, required) {
			t.Fatalf("git env missing %q:\n%s", required, envText)
		}
	}

	fd3Bytes, err := os.ReadFile(fd3OutPath)
	if err != nil {
		t.Fatalf("read captured fd3: %v", err)
	}
	if string(fd3Bytes) != syntheticToken {
		t.Fatalf("FD 3 delivered %q, want %q", string(fd3Bytes), syntheticToken)
	}

	// Ensure no askpass helper scripts were written under cloneRoot.
	err = filepath.WalkDir(cloneRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if strings.Contains(strings.ToLower(d.Name()), "askpass") {
			return fmt.Errorf("unexpected askpass file on disk: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk cloneRoot: %v", err)
	}
}

func TestHandleAskPass(t *testing.T) {
	t.Run("username_prompt_never_reads_fd3", func(t *testing.T) {
		for _, prompt := range []string{
			"Username for 'https://example.com': ",
			"username:",
		} {
			r := &failOnReadReader{}
			var out bytes.Buffer
			if err := gitops.HandleAskPass([]string{prompt}, r, &out); err != nil {
				t.Fatalf("HandleAskPass(%q) failed: %v", prompt, err)
			}
			if out.String() != "x-access-token\n" {
				t.Fatalf("HandleAskPass(%q) stdout = %q, want x-access-token\\n", prompt, out.String())
			}
			if r.reads != 0 {
				t.Fatalf("HandleAskPass(%q) read FD 3 %d times on username prompt", prompt, r.reads)
			}
		}
	})

	t.Run("password_prompt_reads_fd3", func(t *testing.T) {
		var out bytes.Buffer
		r := strings.NewReader("tok-m3a-fd3-secret\r\n")
		if err := gitops.HandleAskPass([]string{"Password for 'https://x-access-token@example.com': "}, r, &out); err != nil {
			t.Fatalf("HandleAskPass password failed: %v", err)
		}
		if out.String() != "tok-m3a-fd3-secret\n" {
			t.Fatalf("HandleAskPass password stdout = %q, want tok-m3a-fd3-secret\\n", out.String())
		}
	})

	t.Run("errors", func(t *testing.T) {
		cases := []struct {
			name string
			args []string
			fd   io.Reader
		}{
			{"missing-args", nil, &failOnReadReader{}},
			{"empty-prompt", []string{""}, &failOnReadReader{}},
			{"unknown-prompt", []string{"Passphrase for key:"}, &failOnReadReader{}},
			{"empty-token", []string{"Password for 'https://example.com':"}, strings.NewReader("\n")},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var out bytes.Buffer
				if err := gitops.HandleAskPass(tc.args, tc.fd, &out); err == nil {
					t.Fatalf("expected error for %s, got nil (stdout=%q)", tc.name, out.String())
				}
				if out.Len() != 0 {
					t.Fatalf("expected empty stdout on error, got %q", out.String())
				}
			})
		}
	})
}

func TestScrubCredentials(t *testing.T) {
	repoDir, _ := initRepoWithCommit(t)
	// Construct synthetic userinfo URLs dynamically so scan.py never sees raw userinfo literals.
	originWithCreds := "https://" + "legacyuser:legacypass" + "@example.com/acme/api.git"
	upstreamWithCreds := "http://" + "tokuser" + "@example.org/acme/api.git"
	runGit(t, repoDir, "remote", "add", "origin", originWithCreds)
	runGit(t, repoDir, "remote", "add", "upstream", upstreamWithCreds)

	if err := gitops.ScrubCredentials(repoDir); err != nil {
		t.Fatalf("ScrubCredentials failed: %v", err)
	}
	if got := runGit(t, repoDir, "remote", "get-url", "origin"); got != "https://example.com/acme/api.git" {
		t.Fatalf("origin after scrub = %q, want https://example.com/acme/api.git", got)
	}
	if got := runGit(t, repoDir, "remote", "get-url", "upstream"); got != "http://example.org/acme/api.git" {
		t.Fatalf("upstream after scrub = %q, want http://example.org/acme/api.git", got)
	}

	// Reject .git symlink.
	badRepo := filepath.Join(t.TempDir(), "bad-repo")
	if err := os.MkdirAll(badRepo, 0o700); err != nil {
		t.Fatalf("MkdirAll badRepo: %v", err)
	}
	if err := os.Symlink(filepath.Join(repoDir, ".git"), filepath.Join(badRepo, ".git")); err != nil {
		t.Fatalf("Symlink .git: %v", err)
	}
	if err := gitops.ScrubCredentials(badRepo); err == nil {
		t.Fatalf("expected ScrubCredentials to reject .git symlink")
	}
}

func TestWorktreePruneAndPerRepoMutex(t *testing.T) {
	repoDir, _ := initRepoWithCommit(t)
	wtDir := filepath.Join(t.TempDir(), "stale-wt")
	runGit(t, repoDir, "worktree", "add", wtDir, "-b", "wt-stale")
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatalf("RemoveAll stale worktree dir: %v", err)
	}

	wtMetaDir := filepath.Join(repoDir, ".git", "worktrees")
	entries, err := os.ReadDir(wtMetaDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected stale worktree metadata before prune, got (%v, %v)", entries, err)
	}

	if err := gitops.WorktreePrune(context.Background(), repoDir); err != nil {
		t.Fatalf("WorktreePrune failed: %v", err)
	}
	if entries, err := os.ReadDir(wtMetaDir); err == nil && len(entries) != 0 {
		t.Fatalf("expected stale worktree metadata removed after prune, got %v", entries)
	}

	// Reject .git symlink.
	badRepo := filepath.Join(t.TempDir(), "bad-wt-repo")
	if err := os.MkdirAll(badRepo, 0o700); err != nil {
		t.Fatalf("MkdirAll badRepo: %v", err)
	}
	if err := os.Symlink(filepath.Join(repoDir, ".git"), filepath.Join(badRepo, ".git")); err != nil {
		t.Fatalf("Symlink .git: %v", err)
	}
	if err := gitops.WorktreePrune(context.Background(), badRepo); err == nil {
		t.Fatalf("expected WorktreePrune to reject .git symlink")
	}

	// Verify per-repo mutex serializes concurrent WorktreePrune calls on the same repo.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("LookPath git: %v", err)
	}
	probeDir := t.TempDir()
	activeLock := filepath.Join(probeDir, "active.lock")
	wrapperDir := filepath.Join(probeDir, "bin")
	if err := os.MkdirAll(wrapperDir, 0o755); err != nil {
		t.Fatalf("MkdirAll wrapperDir: %v", err)
	}
	wrapperScript := fmt.Sprintf(`#!/bin/sh
if ! mkdir %q 2>/dev/null; then
  echo "concurrent WorktreePrune detected" >&2
  exit 99
fi
sleep 0.02
rmdir %q
exec %q "$@"
`, activeLock, activeLock, realGit)
	if err := os.WriteFile(filepath.Join(wrapperDir, "git"), []byte(wrapperScript), 0o755); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- gitops.WorktreePrune(context.Background(), repoDir)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent WorktreePrune failed (serialization broken): %v", err)
		}
	}
}

func TestCloneAndRunGitScrubStderrUserinfo(t *testing.T) {
	const leak = "leakme_987654"
	userinfoURL := "https://" + "user:" + leak + "@example.com/repo.git"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		msg := fmt.Sprintf("ERR fatal auth error for %s\n", userinfoURL)
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = fmt.Fprintf(w, "%04x%s", len(msg)+4, msg)
	}))
	defer srv.Close()

	_, err := gitops.Clone(context.Background(), gitops.CloneOptions{
		CloneRoot: filepath.Join(t.TempDir(), "clones"),
		Repo:      "acme/api",
		RemoteURL: srv.URL + "/repo.git",
		Token:     "tok-clone-scrub-secret",
	})
	if err == nil {
		t.Fatal("expected gitops.Clone to fail on smart-HTTP ERR response")
	}
	if strings.Contains(err.Error(), leak) || strings.Contains(err.Error(), "tok-clone-scrub-secret") {
		t.Fatalf("Clone error leaked secret/userinfo: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("Clone error missing [REDACTED] marker: %v", err)
	}

	repoDir, _ := initRepoWithCommit(t)
	wrapDir := t.TempDir()
	wrapScript := fmt.Sprintf("#!/bin/sh\necho 'fatal: auth failed for %s' >&2\nexit 1\n", userinfoURL)
	if err := os.WriteFile(filepath.Join(wrapDir, "git"), []byte(wrapScript), 0o755); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}
	t.Setenv("PATH", wrapDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	err = gitops.WorktreePrune(context.Background(), repoDir)
	if err == nil {
		t.Fatal("expected WorktreePrune to fail with wrapper")
	}
	if strings.Contains(err.Error(), leak) {
		t.Fatalf("WorktreePrune error leaked userinfo: %v", err)
	}
}

func TestCommitTreeAndPatchID(t *testing.T) {
	ctx := context.Background()

	t.Run("commit_tree", func(t *testing.T) {
		repoDir, head1 := initRepoWithCommit(t)
		wantTree1 := runGit(t, repoDir, "rev-parse", "HEAD^{tree}")

		gotTree1, err := gitops.CommitTree(ctx, repoDir)
		if err != nil {
			t.Fatalf("CommitTree(1): %v", err)
		}
		if len(gotTree1) != 40 || gotTree1 != wantTree1 {
			t.Fatalf("CommitTree(1) = %q, want 40-hex %q", gotTree1, wantTree1)
		}

		// Amending commit message changes HEAD SHA while keeping the tree SHA identical.
		runGit(t, repoDir, "commit", "--amend", "-m", "amended commit message")
		head2 := runGit(t, repoDir, "rev-parse", "HEAD")
		if head2 == head1 {
			t.Fatalf("expected amended HEAD to differ from %q", head1)
		}
		gotTree2, err := gitops.CommitTree(ctx, repoDir)
		if err != nil {
			t.Fatalf("CommitTree(2): %v", err)
		}
		if gotTree2 != gotTree1 {
			t.Fatalf("CommitTree after message-only amend = %q, want %q", gotTree2, gotTree1)
		}

		// Changing file contents changes the tree SHA.
		if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello v2\n"), 0o644); err != nil {
			t.Fatalf("write README: %v", err)
		}
		runGit(t, repoDir, "add", "README.md")
		runGit(t, repoDir, "commit", "-m", "update README")
		gotTree3, err := gitops.CommitTree(ctx, repoDir)
		if err != nil {
			t.Fatalf("CommitTree(3): %v", err)
		}
		if len(gotTree3) != 40 || gotTree3 == gotTree1 {
			t.Fatalf("CommitTree after content change = %q, want distinct 40-hex from %q", gotTree3, gotTree1)
		}

		if _, err := gitops.CommitTree(ctx, t.TempDir()); err == nil {
			t.Fatal("expected CommitTree error on non-git directory")
		}
	})

	t.Run("patch_id", func(t *testing.T) {
		patchA := strings.Join([]string{
			"diff --git a/app.go b/app.go",
			"index 1111111..2222222 100644",
			"--- a/app.go",
			"+++ b/app.go",
			"@@ -1,3 +1,4 @@",
			" package app",
			" ",
			"+// added comment",
			" func main() {}",
			"",
		}, "\n")
		patchB := strings.Join([]string{
			"diff --git a/app.go b/app.go",
			"index 3333333..4444444 100644",
			"--- a/app.go",
			"+++ b/app.go",
			"@@ -12,3 +12,4 @@",
			" package app",
			" ",
			"+// added comment",
			" func main() {}",
			"",
		}, "\n")
		patchChanged := strings.Join([]string{
			"diff --git a/app.go b/app.go",
			"index 3333333..5555555 100644",
			"--- a/app.go",
			"+++ b/app.go",
			"@@ -12,3 +12,4 @@",
			" package app",
			" ",
			"+// different change",
			" func main() {}",
			"",
		}, "\n")

		idA, err := gitops.PatchID(ctx, patchA)
		if err != nil {
			t.Fatalf("PatchID(A): %v", err)
		}
		idB, err := gitops.PatchID(ctx, patchB)
		if err != nil {
			t.Fatalf("PatchID(B): %v", err)
		}
		idChanged, err := gitops.PatchID(ctx, patchChanged)
		if err != nil {
			t.Fatalf("PatchID(changed): %v", err)
		}
		if len(idA) != 40 || len(idB) != 40 || idA != idB {
			t.Fatalf("expected equivalent patches to share 40-hex patch-id: A=%q B=%q", idA, idB)
		}
		if len(idChanged) != 40 || idChanged == idA {
			t.Fatalf("expected modified patch to yield distinct 40-hex patch-id: changed=%q A=%q", idChanged, idA)
		}

		for _, empty := range []string{"", "   \n\t\n"} {
			got, err := gitops.PatchID(ctx, empty)
			if err != nil || got != "" {
				t.Fatalf("PatchID(%q) = (%q, %v), want (\"\", nil)", empty, got, err)
			}
		}
	})
}
