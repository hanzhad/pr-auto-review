package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

type PathOptions struct {
	Explicit string
	Getenv   func(string) string
	Stat     func(string) (fs.FileInfo, error)
	UserHome func() (string, error)
}

type RuntimeDirOptions struct {
	GOOS       string
	Getenv     func(string) string
	Stat       func(string) (fs.FileInfo, error)
	Getuid     func() int
	IsWritable func(string) bool
	UserCache  func() (string, error)
}

var (
	repoSlugRE            = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	literalSecretPatterns = []*regexp.Regexp{
		regexp.MustCompile("gh" + `[pousr]_[A-Za-z0-9]{10,}`),
		regexp.MustCompile("github_" + `pat_[A-Za-z0-9_]{10,}`),
		regexp.MustCompile("sk-" + `ant-[A-Za-z0-9_-]{10,}`),
		regexp.MustCompile("lin_" + `api_[A-Za-z0-9_-]{10,}`),
		regexp.MustCompile("lin_" + `oauth_[A-Za-z0-9._-]{10,}`),
		regexp.MustCompile("-----BEGIN " + `(?:[A-Z0-9]+ )*` + "PRIVATE KEY-----"),
	}
)

func ResolvePath(explicit string) (string, bool, error) {
	return ResolvePathWith(PathOptions{Explicit: explicit})
}

func ResolvePathWith(opts PathOptions) (string, bool, error) {
	if opts.Explicit != "" {
		return opts.Explicit, true, nil
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.Stat == nil {
		opts.Stat = os.Stat
	}
	if opts.UserHome == nil {
		opts.UserHome = os.UserHomeDir
	}
	if p := opts.Getenv("AUTO_REVIEW_CONFIG"); p != "" {
		return p, false, nil
	}
	varLib := filepath.Join("/var", "lib", "auto-review")
	if info, err := opts.Stat("/.dockerenv"); err == nil && info != nil {
		return filepath.Join(varLib, "config.yaml"), false, nil
	}
	if info, err := opts.Stat(varLib); err == nil && info.IsDir() {
		return filepath.Join(varLib, "config.yaml"), false, nil
	}
	if xdg := opts.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "auto-review", "config.yaml"), false, nil
	}
	home, err := opts.UserHome()
	if err != nil || home == "" {
		return "", false, fmt.Errorf("resolve user home directory: %w", err)
	}
	return filepath.Join(home, ".config", "auto-review", "config.yaml"), false, nil
}

func DefaultRuntimeDir() string { return DefaultRuntimeDirWith(RuntimeDirOptions{}) }

func DefaultRuntimeDirWith(opts RuntimeDirOptions) string {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.Stat == nil {
		opts.Stat = os.Stat
	}
	if opts.UserCache == nil {
		opts.UserCache = os.UserCacheDir
	}
	if opts.Getuid == nil {
		opts.Getuid = os.Getuid
	}
	if opts.IsWritable == nil {
		opts.IsWritable = defaultDirWritable
	}
	if v := cmp.Or(opts.Getenv("AUTO_REVIEW_RUNTIME_DIR"), opts.Getenv("AUTO_REVIEW_TOKEN_DIR")); v != "" {
		return v
	}
	if cmp.Or(opts.GOOS, runtime.GOOS) == "linux" {
		if _, err := opts.Stat("/.dockerenv"); err == nil {
			return "/run/auto-review"
		}
		if xdg := opts.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
			return filepath.Join(xdg, "auto-review")
		}
		if runUser := fmt.Sprintf("/run/user/%d", opts.Getuid()); opts.IsWritable(runUser) {
			return filepath.Join(runUser, "auto-review")
		}
	}
	if cacheDir, err := opts.UserCache(); err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "auto-review", "run")
	}
	return filepath.Join(os.TempDir(), "auto-review", "run")
}

func defaultDirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return false
	}
	_ = f.Close()
	_ = os.Remove(f.Name())
	return true
}

func Load(path string) (model.Config, error) {
	raw, err := decodeFile(path)
	if err != nil {
		return model.Config{}, err
	}
	applyDefaults(&raw)
	return raw, validate(&raw)
}

func LoadOrDefault(path string, explicit bool) (model.Config, error) {
	cfg, err := Load(path)
	if err == nil || explicit || !errors.Is(err, os.ErrNotExist) {
		return cfg, err
	}
	cfg = model.Config{Version: 2}
	applyDefaults(&cfg)
	return cfg, validate(&cfg)
}

func decodeFile(path string) (model.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return model.Config{}, err
	}
	if hasLiteralSecret(string(data)) {
		return model.Config{}, invalidErr("literal secret detected in config")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var cfg model.Config
	if err := dec.Decode(&cfg); err != nil {
		return model.Config{}, invalidErr("%v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return model.Config{}, invalidErr("multiple YAML documents not allowed")
	}
	return cfg, nil
}

func applyDefaults(cfg *model.Config) {
	cfg.Interval, cfg.Secrets.Mode = cmp.Or(cfg.Interval, "180s"), cmp.Or(cfg.Secrets.Mode, "ram")
	cfg.Concurrency, cfg.MemoryFloorMB, cfg.ReviewMemoryMB = cmp.Or(cfg.Concurrency, 2), cmp.Or(cfg.MemoryFloorMB, 1500), cmp.Or(cfg.ReviewMemoryMB, 1024)
	cfg.SlotsPerTick = cmp.Or(cfg.SlotsPerTick, cfg.Concurrency)
	if cfg.Secrets.RuntimeDir == "" {
		cfg.Secrets.RuntimeDir = DefaultRuntimeDir()
	}
	d := &cfg.Defaults
	d.Forge, d.Tracker, d.Harness, d.Model = cmp.Or(d.Forge, "github"), cmp.Or(d.Tracker, "github-issues"), cmp.Or(d.Harness, "claude-code"), cmp.Or(d.Model, "sonnet")
	d.PlanOver, d.PlanOverFiles, d.ReadBudget = cmp.Or(d.PlanOver, 1500), cmp.Or(d.PlanOverFiles, 40), cmp.Or(d.ReadBudget, 150000)
	d.Timeout, d.CheckRunName = cmp.Or(d.Timeout, "900s"), cmp.Or(d.CheckRunName, "auto-review")
	if d.CIGate == nil {
		v := true
		d.CIGate = &v
	}
	if d.SkipLabels == nil {
		d.SkipLabels = []string{"no-review"}
	}
}

func validate(cfg *model.Config) error {
	iv, ierr := time.ParseDuration(cfg.Interval)
	d := cfg.Defaults
	td, terr := time.ParseDuration(d.Timeout)
	if cfg.Version != 2 || ierr != nil || iv <= 0 || terr != nil || td <= 0 ||
		cfg.Concurrency <= 0 || cfg.SlotsPerTick <= 0 || cfg.MemoryFloorMB <= 0 || cfg.ReviewMemoryMB <= 0 ||
		(cfg.Secrets.Mode != "ram" && cfg.Secrets.Mode != "vps") ||
		d.PlanOver <= 0 || d.PlanOverFiles <= 0 || d.ReadBudget <= 0 || d.SmallUnder < 0 || (d.SmallModel != "") != (d.SmallUnder > 0) {
		return invalidErr("invalid top-level, secrets, or defaults configuration")
	}
	for name, p := range cfg.Auth {
		if strings.TrimSpace(name) == "" || hasLiteralSecret(p.PrivateKeySecret, p.TokenSecret, p.BaseURL, p.Endpoint) ||
			(p.Kind == "github-app" && (p.AppID <= 0 || p.InstallationID <= 0 || strings.TrimSpace(p.PrivateKeySecret) == "")) ||
			((p.Kind == "github-pat" || p.Kind == "linear") && strings.TrimSpace(p.TokenSecret) == "") ||
			!slices.Contains([]string{"github-app", "github-pat", "linear", "claude-code", "agy"}, p.Kind) {
			return invalidErr("invalid auth profile %q (%s)", name, p.Kind)
		}
	}
	if err := validateBinding(cfg.Auth, d.Forge, d.Tracker, d.Harness, d.ForgeAuth, d.TrackerAuth, d.HarnessAuth, d.PublishCheckRun, "defaults"); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(cfg.Repos))
	for _, r := range cfg.Repos {
		key := strings.ToLower(r.Repo)
		if _, dup := seen[key]; !isValidRepoSlug(r.Repo) || dup {
			return invalidErr("invalid or duplicate repo %q", r.Repo)
		}
		seen[key] = struct{}{}
		if hasLiteralSecret(r.PausedReason, r.ForgeAuth, r.TrackerAuth, r.HarnessAuth) ||
			(r.SmallUnder != nil && *r.SmallUnder <= 0) || ((r.SmallModel != "") != (r.SmallUnder != nil)) {
			return invalidErr("invalid repo config for %q", r.Repo)
		}
		pub := d.PublishCheckRun
		if r.PublishCheckRun != nil {
			pub = *r.PublishCheckRun
		}
		if err := validateBinding(cfg.Auth, cmp.Or(r.Forge, d.Forge), cmp.Or(r.Tracker, d.Tracker), cmp.Or(r.Harness, d.Harness),
			cmp.Or(r.ForgeAuth, d.ForgeAuth), cmp.Or(r.TrackerAuth, d.TrackerAuth), cmp.Or(r.HarnessAuth, d.HarnessAuth), pub, "repo "+r.Repo,
		); err != nil {
			return err
		}
	}
	return nil
}

func validateBinding(auth map[string]model.AuthProfile, forge, tracker, harness, forgeAuth, trackerAuth, harnessAuth string, pubCheckRun bool, scope string) error {
	if forge != "github" || (tracker != "github-issues" && tracker != "linear") || (harness != "claude-code" && harness != "agy") {
		return invalidErr("%s: unsupported adapter (%s/%s/%s)", scope, forge, tracker, harness)
	}
	if trackerAuth == "" && tracker == "github-issues" {
		trackerAuth = forgeAuth
	}
	for _, c := range []struct {
		field, ref string
		match      func(string) bool
	}{
		{"forge_auth", forgeAuth, isForgeKind},
		{"tracker_auth", trackerAuth, func(k string) bool {
			return (tracker == "linear" && k == "linear") || (tracker != "linear" && isForgeKind(k))
		}},
		{"harness_auth", harnessAuth, func(k string) bool { return k == harness }},
	} {
		if c.ref != "" {
			if prof, ok := auth[c.ref]; !ok || !c.match(prof.Kind) {
				return invalidErr("%s.%s invalid or incompatible profile %q", scope, c.field, c.ref)
			}
		}
	}
	if pubCheckRun && forgeAuth != "" && auth[forgeAuth].Kind == "github-pat" {
		return invalidErr("%s: publish_check_run requires github-app", scope)
	}
	return nil
}

func isForgeKind(k string) bool { return k == "github-app" || k == "github-pat" }

func hasLiteralSecret(vals ...string) bool {
	return slices.ContainsFunc(vals, func(s string) bool {
		return slices.ContainsFunc(literalSecretPatterns, func(rx *regexp.Regexp) bool { return rx.MatchString(s) })
	})
}

func isValidRepoSlug(slug string) bool {
	owner, repo, ok := strings.Cut(slug, "/")
	return ok && repoSlugRE.MatchString(slug) && owner != "." && owner != ".." && repo != "." && repo != ".."
}

func invalidErr(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{model.ErrConfigInvalid}, args...)...)
}

func RepoList(path string, explicit bool) ([]model.RepoConfig, error) {
	cfg, err := LoadOrDefault(path, explicit)
	return cfg.Repos, err
}

func RepoAdd(path string, repo model.RepoConfig, update bool) (model.Config, error) {
	return mutateRepos(path, repo.Repo, true, func(raw *model.Config, idx int) error {
		if idx >= 0 {
			if !update {
				return invalidErr("repo %q already exists (pass --update to modify)", repo.Repo)
			}
			dst := &raw.Repos[idx]
			dst.Forge, dst.ForgeAuth = cmp.Or(repo.Forge, dst.Forge), cmp.Or(repo.ForgeAuth, dst.ForgeAuth)
			dst.Tracker, dst.TrackerAuth = cmp.Or(repo.Tracker, dst.Tracker), cmp.Or(repo.TrackerAuth, dst.TrackerAuth)
			dst.Harness, dst.HarnessAuth = cmp.Or(repo.Harness, dst.Harness), cmp.Or(repo.HarnessAuth, dst.HarnessAuth)
			dst.Model, dst.SmallModel = cmp.Or(repo.Model, dst.Model), cmp.Or(repo.SmallModel, dst.SmallModel)
			dst.SmallUnder, dst.ReviewAll = cmp.Or(repo.SmallUnder, dst.SmallUnder), cmp.Or(repo.ReviewAll, dst.ReviewAll)
			dst.SelfReview, dst.SkipBots = cmp.Or(repo.SelfReview, dst.SelfReview), cmp.Or(repo.SkipBots, dst.SkipBots)
			dst.CIGate, dst.PublishCheckRun = cmp.Or(repo.CIGate, dst.CIGate), cmp.Or(repo.PublishCheckRun, dst.PublishCheckRun)
			if repo.SkipBranches != nil {
				dst.SkipBranches = repo.SkipBranches
			}
			if repo.SkipLabels != nil {
				dst.SkipLabels = repo.SkipLabels
			}
			if repo.SkipIfOnly != nil {
				dst.SkipIfOnly = repo.SkipIfOnly
			}
			return nil
		}
		raw.Repos = append(raw.Repos, repo)
		return nil
	})
}

func RepoPause(path, repoSlug, reason string) (model.Config, error) {
	return setRepoPaused(path, repoSlug, true, reason)
}

func RepoResume(path, repoSlug string) (model.Config, error) {
	return setRepoPaused(path, repoSlug, false, "")
}

func setRepoPaused(path, repoSlug string, paused bool, reason string) (model.Config, error) {
	return mutateRepos(path, repoSlug, false, func(raw *model.Config, idx int) error {
		if idx < 0 {
			return invalidErr("repo %q not found", repoSlug)
		}
		raw.Repos[idx].Paused, raw.Repos[idx].PausedReason = paused, reason
		return nil
	})
}

func mutateRepos(path, slug string, createIfAbsent bool, fn func(*model.Config, int) error) (model.Config, error) {
	if !isValidRepoSlug(slug) {
		return model.Config{}, invalidErr("invalid repo slug %q", slug)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return model.Config{}, err
	}
	lockFile, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return model.Config{}, err
	}
	defer func() { _ = flockUnlock(lockFile.Fd()); _ = lockFile.Close() }()
	if err := flockExclusive(lockFile.Fd()); err != nil {
		return model.Config{}, err
	}
	raw, err := decodeFile(path)
	if err != nil {
		if !createIfAbsent || !errors.Is(err, os.ErrNotExist) {
			return model.Config{}, err
		}
		raw = model.Config{Version: 2}
	}
	idx := -1
	for i := range raw.Repos {
		if strings.EqualFold(raw.Repos[i].Repo, slug) {
			idx = i
			break
		}
	}
	if err := fn(&raw, idx); err != nil {
		return model.Config{}, err
	}
	validated := raw
	applyDefaults(&validated)
	if err := validate(&validated); err != nil {
		return model.Config{}, err
	}
	return validated, writeConfigAtomic(path, &raw)
}

func writeConfigAtomic(path string, cfg *model.Config) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config.yaml.tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	_, werr := tmp.Write(data)
	if err = cmp.Or(werr, tmp.Chmod(0o600), tmp.Sync(), tmp.Close()); err != nil {
		_ = tmp.Close()
		return err
	}
	return os.Rename(tmpName, path)
}
