package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type FetchPROptions struct {
	RepoDir, BaseRef, Token string
	PR                      int
}

type WorktreeAddOptions struct {
	RepoDir, WorktreeDir, ExpectedHeadSHA string
	PR                                    int
}

func validateRef(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") || strings.Contains(ref, "..") || strings.ContainsAny(ref, " \t\r\n\x00") {
		return fmt.Errorf("invalid git ref %q", ref)
	}
	return nil
}

func FetchPR(ctx context.Context, opts FetchPROptions) error {
	if opts.RepoDir == "" || opts.PR <= 0 {
		return fmt.Errorf("invalid fetch options: pr=%d", opts.PR)
	}
	mu := repoMutex(opts.RepoDir)
	mu.Lock()
	defer mu.Unlock()
	if err := cmp.Or(validateRef(opts.BaseRef), checkGitDir(opts.RepoDir), scrubCredentialsLocked(ctx, opts.RepoDir)); err != nil {
		return err
	}
	return runGitWithAskPass(ctx, opts.RepoDir, opts.Token, "fetch", "--", "origin",
		"+"+opts.BaseRef+":refs/remotes/origin/"+opts.BaseRef, fmt.Sprintf("+refs/pull/%d/head:refs/review/pr-%d", opts.PR, opts.PR))
}

func WorktreeAdd(ctx context.Context, opts WorktreeAddOptions) (string, error) {
	if opts.RepoDir == "" || opts.WorktreeDir == "" || opts.PR <= 0 || strings.TrimSpace(opts.ExpectedHeadSHA) == "" {
		return "", errors.New("invalid worktree add options")
	}
	mu := repoMutex(opts.RepoDir)
	mu.Lock()
	defer mu.Unlock()
	wtDir := filepath.Clean(opts.WorktreeDir)
	if err := cmp.Or(checkGitDir(opts.RepoDir), os.MkdirAll(filepath.Dir(wtDir), 0o700)); err != nil {
		return "", err
	}
	if _, err := os.Lstat(wtDir); err == nil || !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("worktree %q unavailable", wtDir)
	}
	if _, err := runGit(ctx, opts.RepoDir, "worktree", "add", "--detach", "--", wtDir, fmt.Sprintf("refs/review/pr-%d", opts.PR)); err != nil {
		cleanupWT(ctx, opts.RepoDir, wtDir)
		return "", err
	}
	if head, err := runGit(ctx, wtDir, "rev-parse", "HEAD"); err != nil || strings.TrimSpace(head) != opts.ExpectedHeadSHA {
		cleanupWT(ctx, opts.RepoDir, wtDir)
		return "", cmp.Or(err, fmt.Errorf("worktree HEAD %q != %q", strings.TrimSpace(head), opts.ExpectedHeadSHA))
	}
	return wtDir, nil
}

func WorktreeRemove(ctx context.Context, repoDir, worktreeDir string) error {
	if repoDir == "" || worktreeDir == "" {
		return errors.New("invalid worktree remove arguments")
	}
	mu := repoMutex(repoDir)
	mu.Lock()
	defer mu.Unlock()
	wtDir := filepath.Clean(worktreeDir)
	if err := checkGitDir(repoDir); err != nil {
		return err
	}
	if info, err := os.Lstat(wtDir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("worktree %q must not be a symlink", wtDir)
	}
	cleanupWT(ctx, repoDir, wtDir)
	return nil
}

func cleanupWT(ctx context.Context, repoDir, wtDir string) {
	_, _ = runGit(ctx, repoDir, "worktree", "remove", "--force", "--", wtDir)
	if info, err := os.Lstat(wtDir); err == nil && info.Mode()&os.ModeSymlink == 0 {
		_ = os.RemoveAll(wtDir)
	}
	_, _ = runGit(ctx, repoDir, "worktree", "prune")
}

func resolveBaseRef(ctx context.Context, dir, baseRef string) (string, error) {
	if err := cmp.Or(checkGitDir(dir), validateRef(baseRef)); err != nil {
		return "", err
	}
	for _, c := range []string{"refs/remotes/origin/" + baseRef, baseRef} {
		if _, err := runGit(ctx, dir, "rev-parse", "--verify", "-q", c+"^{commit}"); err == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("base ref %q not found", baseRef)
}

func PatchAgainst(ctx context.Context, wtDir, baseRef string) (string, error) {
	return runBase(ctx, wtDir, baseRef, "-c", "diff.renames=true", "diff", "-M", "--no-color", "--no-ext-diff", "...HEAD")
}

func isHex40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CommitTree returns the 40-hex Git tree SHA for HEAD in wtDir.
func CommitTree(ctx context.Context, wtDir string) (string, error) {
	if err := checkGitDir(wtDir); err != nil {
		return "", err
	}
	out, err := runGit(ctx, wtDir, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return "", err
	}
	tree := strings.ToLower(strings.TrimSpace(out))
	if !isHex40(tree) {
		return "", fmt.Errorf("invalid commit tree SHA %q", tree)
	}
	return tree, nil
}

// PatchID computes the stable 40-hex Git patch-id for patch, returning "" on empty input.
func PatchID(ctx context.Context, patch string) (string, error) {
	if strings.TrimSpace(patch) == "" {
		return "", nil
	}
	cmd := exec.CommandContext(ctx, "git", "patch-id", "--stable")
	cmd.Env = scrubbedGitEnv("", false)
	cmd.Stdin = strings.NewReader(patch)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git patch-id --stable: %w (%s)", err, secret.NewScrubber().Scrub(strings.TrimSpace(stderr.String())))
	}
	fields := strings.Fields(stdout.String())
	if len(fields) == 0 {
		return "", nil
	}
	id := strings.ToLower(fields[0])
	if !isHex40(id) {
		return "", fmt.Errorf("invalid git patch-id %q", id)
	}
	return id, nil
}

func CommitsAgainst(ctx context.Context, wtDir, baseRef string) (string, error) {
	out, err := runBase(ctx, wtDir, baseRef, "log", "--oneline", "--no-color", "..HEAD")
	return strings.TrimRight(out, "\r\n"), err
}

func runBase(ctx context.Context, dir, baseRef string, args ...string) (string, error) {
	base, err := resolveBaseRef(ctx, dir, baseRef)
	if err != nil {
		return "", err
	}
	args[len(args)-1] = base + args[len(args)-1]
	return runGit(ctx, dir, args...)
}

func AttributesSet(ctx context.Context, repoDir, baseRef, attr string, paths []string) ([]string, error) {
	mu := repoMutex(repoDir)
	mu.Lock()
	defer mu.Unlock()
	base, err := resolveBaseRef(ctx, repoDir, baseRef)
	if err = cmp.Or(validateRef(attr), err); err != nil || len(paths) == 0 {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp("", "auto-review-attr-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	runIdx := func(stdin string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env, cmd.Stdin = repoDir, append(scrubbedGitEnv("", false), "GIT_INDEX_FILE="+filepath.Join(tmpDir, "index")), strings.NewReader(stdin)
		return cmd.CombinedOutput()
	}
	if out, err := runIdx("", "read-tree", base); err != nil {
		return nil, fmt.Errorf("git read-tree: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	out, err := runIdx(strings.Join(paths, "\x00")+"\x00", "check-attr", "--cached", "--stdin", "-z", attr)
	if err != nil {
		return nil, fmt.Errorf("git check-attr: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var matched []string
	for p := bytes.Split(out, []byte{0}); len(p) >= 3; p = p[3:] {
		if v := string(p[2]); v == "set" || v == "true" {
			matched = append(matched, string(p[0]))
		}
	}
	return matched, nil
}

const askPassMaxTokenBytes = 1 << 20

var (
	repoSlugRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	repoMuMap  sync.Map // normalized repo path -> *sync.Mutex

	allowedGitEnv = map[string]bool{
		"PATH":            true,
		"HOME":            true,
		"TMPDIR":          true,
		"TEMP":            true,
		"TMP":             true,
		"LANG":            true,
		"LC_ALL":          true,
		"LC_CTYPE":        true,
		"TZ":              true,
		"SSL_CERT_FILE":   true,
		"SSL_CERT_DIR":    true,
		"GIT_SSL_CAINFO":  true,
		"GIT_SSL_CAPATH":  true,
		"HTTP_PROXY":      true,
		"HTTPS_PROXY":     true,
		"NO_PROXY":        true,
		"http_proxy":      true,
		"https_proxy":     true,
		"no_proxy":        true,
		"XDG_CONFIG_HOME": true,
		"XDG_CACHE_HOME":  true,
		"USER":            true,
		"LOGNAME":         true,
	}
)

// CloneRootOptions overrides environment and filesystem lookups for testing DefaultCloneRootWith.
type CloneRootOptions struct {
	Getenv    func(string) string
	Stat      func(string) (fs.FileInfo, error)
	UserCache func() (string, error)
}

// CloneOptions configures a credential-free repository clone.
type CloneOptions struct {
	CloneRoot string
	Repo      string
	RemoteURL string
	Token     string
}

// DefaultCloneRoot resolves the clone root directory using environment and platform defaults.
func DefaultCloneRoot() string {
	return DefaultCloneRootWith(CloneRootOptions{})
}

// DefaultCloneRootWith resolves the clone root directory with injectable OS dependencies.
func DefaultCloneRootWith(opts CloneRootOptions) string {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.Stat == nil {
		opts.Stat = os.Stat
	}
	if opts.UserCache == nil {
		opts.UserCache = os.UserCacheDir
	}

	if v := opts.Getenv("AUTO_REVIEW_CLONE_ROOT"); v != "" {
		return v
	}
	varLib := filepath.Join("/var", "lib", "auto-review")
	if info, err := opts.Stat("/.dockerenv"); err == nil && info != nil {
		return filepath.Join(varLib, "clones")
	}
	if info, err := opts.Stat(varLib); err == nil && info.IsDir() {
		return filepath.Join(varLib, "clones")
	}
	if cacheDir, err := opts.UserCache(); err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "auto-review", "clones")
	}
	if dir, err := os.MkdirTemp("", "auto-review-clones-*"); err == nil {
		return dir
	}
	return filepath.Join(os.TempDir(), "auto-review", "clones")
}

// EnsureCloneRoot creates or validates root as a non-symlink 0700 directory.
func EnsureCloneRoot(root string) (string, error) {
	if root == "" {
		root = DefaultCloneRoot()
	}
	root = filepath.Clean(root)
	info, err := os.Lstat(root)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err := os.MkdirAll(root, 0o700); err != nil {
			return "", err
		}
		if err := os.Chmod(root, 0o700); err != nil {
			return "", err
		}
		return root, nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("clone root %q must not be a symlink", root)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("clone root %q is not a directory", root)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(root, 0o700); err != nil {
			return "", err
		}
	}
	return root, nil
}

// EnsureWorktreeRoot creates or validates <cloneRoot>/.worktrees as a non-symlink 0700 directory.
func EnsureWorktreeRoot(cloneRoot string) (string, error) {
	root, err := EnsureCloneRoot(cloneRoot)
	if err != nil {
		return "", err
	}
	wtRoot := filepath.Join(root, ".worktrees")
	info, err := os.Lstat(wtRoot)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err := os.MkdirAll(wtRoot, 0o700); err != nil {
			return "", err
		}
		if err := os.Chmod(wtRoot, 0o700); err != nil {
			return "", err
		}
		return wtRoot, nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("worktree root %q must not be a symlink", wtRoot)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("worktree root %q is not a directory", wtRoot)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(wtRoot, 0o700); err != nil {
			return "", err
		}
	}
	return wtRoot, nil
}

// ValidateRepoSlug verifies that slug has the form owner/repo without dot segments.
func ValidateRepoSlug(slug string) (string, string, error) {
	owner, name, ok := strings.Cut(slug, "/")
	if !ok || !repoSlugRE.MatchString(slug) || owner == "." || owner == ".." || name == "." || name == ".." {
		return "", "", fmt.Errorf("invalid repo slug %q", slug)
	}
	return owner, name, nil
}

// Clone clones opts.Repo into CloneRoot/<owner>/<repo> without writing credentials to disk or env.
func Clone(ctx context.Context, opts CloneOptions) (string, error) {
	owner, name, err := ValidateRepoSlug(opts.Repo)
	if err != nil {
		return "", err
	}
	cloneRoot, err := EnsureCloneRoot(opts.CloneRoot)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(cloneRoot, owner, name)

	mu := repoMutex(dest)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return "", err
	}

	dest = filepath.Clean(dest)
	info, statErr := os.Lstat(dest)
	if statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("clone destination %q must be a directory", dest)
		}
		if err := checkGitDir(dest); err != nil {
			return "", err
		}
		if err := scrubCredentialsLocked(ctx, dest); err != nil {
			return "", err
		}
		return dest, nil
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}

	remoteURL := opts.RemoteURL
	if remoteURL == "" {
		remoteURL = fmt.Sprintf("https://github.com/%s.git", opts.Repo)
	} else if scrubbed, changed := scrubURL(remoteURL); changed {
		remoteURL = scrubbed
	}

	if err := runGitWithAskPass(ctx, "", opts.Token, "clone", "--", remoteURL, dest); err != nil {
		_ = os.RemoveAll(dest)
		return "", err
	}
	if err := os.Chmod(dest, 0o700); err != nil {
		return "", err
	}
	if err := checkGitDir(dest); err != nil {
		return "", err
	}
	if err := scrubCredentialsLocked(ctx, dest); err != nil {
		return "", err
	}
	return dest, nil
}

// HandleAskPass answers git's GIT_ASKPASS prompt without reading the secret FD on username prompts.
func HandleAskPass(args []string, fd io.Reader, stdout io.Writer) error {
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		return errors.New("missing askpass prompt")
	}
	prompt := strings.ToLower(strings.TrimSpace(args[0]))
	switch {
	case strings.HasPrefix(prompt, "username"):
		_, err := io.WriteString(stdout, "x-access-token\n")
		return err
	case strings.HasPrefix(prompt, "password"):
		if fd == nil {
			return errors.New("missing askpass token reader")
		}
		data, err := io.ReadAll(io.LimitReader(fd, askPassMaxTokenBytes+1))
		if err != nil {
			return fmt.Errorf("read askpass token: %w", err)
		}
		if len(data) > askPassMaxTokenBytes {
			return errors.New("askpass token exceeds maximum size")
		}
		token := strings.TrimRight(string(data), "\r\n")
		if strings.TrimSpace(token) == "" {
			return errors.New("empty askpass token")
		}
		_, err = io.WriteString(stdout, token+"\n")
		return err
	default:
		return fmt.Errorf("unsupported askpass prompt: %q", args[0])
	}
}

// ScrubCredentials strips embedded HTTP/HTTPS userinfo from every remote URL in repoDir.
func ScrubCredentials(repoDir string) error {
	mu := repoMutex(repoDir)
	mu.Lock()
	defer mu.Unlock()
	return scrubCredentialsLocked(context.Background(), repoDir)
}

func scrubCredentialsLocked(ctx context.Context, repoDir string) error {
	if err := checkGitDir(repoDir); err != nil {
		return err
	}
	out, err := runGit(ctx, repoDir, "remote")
	if err != nil {
		return err
	}
	for _, remote := range strings.Fields(out) {
		rawURL, err := runGit(ctx, repoDir, "remote", "get-url", remote)
		if err != nil {
			return err
		}
		rawURL = strings.TrimSpace(rawURL)
		if clean, changed := scrubURL(rawURL); changed {
			if _, err := runGit(ctx, repoDir, "remote", "set-url", remote, clean); err != nil {
				return err
			}
		}
		pushURL, err := runGit(ctx, repoDir, "remote", "get-url", "--push", remote)
		if err == nil {
			pushURL = strings.TrimSpace(pushURL)
			if clean, changed := scrubURL(pushURL); changed {
				if _, err := runGit(ctx, repoDir, "remote", "set-url", "--push", remote, clean); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// WorktreePrune removes stale git worktree metadata under repoDir while holding the per-repo mutex.
func WorktreePrune(ctx context.Context, repoDir string) error {
	mu := repoMutex(repoDir)
	mu.Lock()
	defer mu.Unlock()

	if err := checkGitDir(repoDir); err != nil {
		return err
	}
	_, err := runGit(ctx, repoDir, "worktree", "prune")
	return err
}

func checkGitDir(repoDir string) error {
	repoDir = filepath.Clean(repoDir)
	info, err := os.Lstat(repoDir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("repo %q must be a directory", repoDir)
	}
	gitPath := filepath.Clean(filepath.Join(repoDir, ".git"))
	gInfo, err := os.Lstat(gitPath)
	if err != nil {
		return err
	}
	if gInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf(".git path %q must not be a symlink", gitPath)
	}
	return nil
}

func scrubURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw, false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return raw, false
	}
	u.User = nil
	return u.String(), true
}

func repoMutex(repoDir string) *sync.Mutex {
	key := repoDir
	if abs, err := filepath.Abs(repoDir); err == nil {
		key = abs
	}
	key = filepath.Clean(key)
	mu, _ := repoMuMap.LoadOrStore(key, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

func scrubbedGitEnv(askPassExe string, withFD bool) []string {
	env := make([]string, 0, len(allowedGitEnv)+6)
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if ok && allowedGitEnv[k] {
			env = append(env, entry)
		}
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=credential.username",
		"GIT_CONFIG_VALUE_0=x-access-token",
	)
	if withFD && askPassExe != "" {
		env = append(env,
			"AUTO_REVIEW_ASKPASS_FD=3",
			"GIT_ASKPASS="+askPassExe,
		)
	}
	return env
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = scrubbedGitEnv("", false)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, secret.NewScrubber().Scrub(strings.TrimSpace(stderr.String())))
	}
	return stdout.String(), nil
}

func runGitWithAskPass(ctx context.Context, dir, token string, args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable for GIT_ASKPASS: %w", err)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = scrubbedGitEnv(exe, true)

	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create askpass pipe: %w", err)
	}
	cmd.ExtraFiles = []*os.File{r}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()
		return fmt.Errorf("start git %s: %w", args[0], err)
	}
	_ = r.Close()
	go func() {
		_, _ = io.WriteString(w, token)
		_ = w.Close()
	}()

	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if token != "" {
			msg = strings.ReplaceAll(msg, token, "[REDACTED]")
		}
		return fmt.Errorf("git %s: %w (%s)", args[0], err, secret.NewScrubber().Scrub(msg))
	}
	return nil
}
