package config_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

type fakeFileInfo struct {
	name string
	dir  bool
}

func (f fakeFileInfo) Name() string { return f.name }
func (f fakeFileInfo) Size() int64  { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode {
	if f.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

func writeConfigFile(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}
	return path
}

func TestResolvePathPrecedence(t *testing.T) {
	cases := []struct {
		name         string
		explicit     string
		env          map[string]string
		container    bool
		varLibDir    bool
		homeDir      string
		wantPath     string
		wantExplicit bool
	}{
		{
			name:         "explicit-flag-wins",
			explicit:     "/tmp/explicit-config.yaml",
			env:          map[string]string{"AUTO_REVIEW_CONFIG": "/tmp/env-config.yaml", "XDG_CONFIG_HOME": "/tmp/xdg"},
			container:    true,
			homeDir:      "/home/user",
			wantPath:     "/tmp/explicit-config.yaml",
			wantExplicit: true,
		},
		{
			name:         "env-beats-container-and-xdg",
			env:          map[string]string{"AUTO_REVIEW_CONFIG": "/tmp/env-config.yaml", "XDG_CONFIG_HOME": "/tmp/xdg"},
			container:    true,
			homeDir:      "/home/user",
			wantPath:     "/tmp/env-config.yaml",
			wantExplicit: false,
		},
		{
			name:         "container-dockerenv-beats-xdg",
			env:          map[string]string{"XDG_CONFIG_HOME": "/tmp/xdg"},
			container:    true,
			homeDir:      "/home/user",
			wantPath:     filepath.Join("/var", "lib", "auto-review", "config.yaml"),
			wantExplicit: false,
		},
		{
			name:         "container-varlib-beats-xdg",
			env:          map[string]string{"XDG_CONFIG_HOME": "/tmp/xdg"},
			varLibDir:    true,
			homeDir:      "/home/user",
			wantPath:     filepath.Join("/var", "lib", "auto-review", "config.yaml"),
			wantExplicit: false,
		},
		{
			name:         "xdg-config-home-beats-home-fallback",
			env:          map[string]string{"XDG_CONFIG_HOME": "/tmp/xdg-custom"},
			homeDir:      "/home/user",
			wantPath:     filepath.Join("/tmp/xdg-custom", "auto-review", "config.yaml"),
			wantExplicit: false,
		},
		{
			name:         "home-dot-config-fallback",
			env:          map[string]string{},
			homeDir:      "/home/user",
			wantPath:     filepath.Join("/home/user", ".config", "auto-review", "config.yaml"),
			wantExplicit: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, explicit, err := config.ResolvePathWith(config.PathOptions{
				Explicit: tc.explicit,
				Getenv: func(k string) string {
					return tc.env[k]
				},
				Stat: func(p string) (fs.FileInfo, error) {
					if tc.container && p == "/.dockerenv" {
						return fakeFileInfo{name: ".dockerenv"}, nil
					}
					if tc.varLibDir && p == filepath.Join("/var", "lib", "auto-review") {
						return fakeFileInfo{name: "auto-review", dir: true}, nil
					}
					return nil, os.ErrNotExist
				},
				UserHome: func() (string, error) {
					return tc.homeDir, nil
				},
			})
			if err != nil {
				t.Fatalf("ResolvePathWith failed: %v", err)
			}
			if got != tc.wantPath || explicit != tc.wantExplicit {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, explicit, tc.wantPath, tc.wantExplicit)
			}
		})
	}

	t.Setenv("AUTO_REVIEW_CONFIG", "/tmp/from-env.yaml")
	got, explicit, err := config.ResolvePath("/tmp/from-flag.yaml")
	if err != nil {
		t.Fatalf("ResolvePath explicit failed: %v", err)
	}
	if got != "/tmp/from-flag.yaml" || !explicit {
		t.Fatalf("ResolvePath explicit got (%q, %v), want (/tmp/from-flag.yaml, true)", got, explicit)
	}
	got, explicit, err = config.ResolvePath("")
	if err != nil {
		t.Fatalf("ResolvePath env failed: %v", err)
	}
	if got != "/tmp/from-env.yaml" || explicit {
		t.Fatalf("ResolvePath env got (%q, %v), want (/tmp/from-env.yaml, false)", got, explicit)
	}
}

func TestRuntimeDirDefaultsAndOverrides(t *testing.T) {
	cases := []struct {
		name     string
		opts     config.RuntimeDirOptions
		wantPath string
	}{
		{
			name: "runtime-dir-env-beats-token-dir",
			opts: config.RuntimeDirOptions{
				GOOS: "linux",
				Getenv: func(k string) string {
					return map[string]string{"AUTO_REVIEW_RUNTIME_DIR": "/run/custom", "AUTO_REVIEW_TOKEN_DIR": "/run/legacy"}[k]
				},
			},
			wantPath: "/run/custom",
		},
		{
			name: "token-dir-env-fallback",
			opts: config.RuntimeDirOptions{
				GOOS:   "linux",
				Getenv: func(k string) string { return map[string]string{"AUTO_REVIEW_TOKEN_DIR": "/run/legacy"}[k] },
			},
			wantPath: "/run/legacy",
		},
		{
			name: "linux-container-default",
			opts: config.RuntimeDirOptions{
				GOOS:   "linux",
				Getenv: func(string) string { return "" },
				Stat: func(p string) (fs.FileInfo, error) {
					if p == "/.dockerenv" {
						return fakeFileInfo{name: ".dockerenv"}, nil
					}
					return nil, os.ErrNotExist
				},
			},
			wantPath: "/run/auto-review",
		},
		{
			name: "linux-host-xdg-runtime-dir",
			opts: config.RuntimeDirOptions{
				GOOS:   "linux",
				Getenv: func(k string) string { return map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"}[k] },
				Stat:   func(string) (fs.FileInfo, error) { return nil, os.ErrNotExist },
			},
			wantPath: filepath.Join("/run/user/1000", "auto-review"),
		},
		{
			name: "linux-host-writable-run-user",
			opts: config.RuntimeDirOptions{
				GOOS:       "linux",
				Getenv:     func(string) string { return "" },
				Stat:       func(string) (fs.FileInfo, error) { return nil, os.ErrNotExist },
				Getuid:     func() int { return 1000 },
				IsWritable: func(p string) bool { return p == "/run/user/1000" },
			},
			wantPath: filepath.Join("/run/user/1000", "auto-review"),
		},
		{
			name: "linux-host-cache-fallback",
			opts: config.RuntimeDirOptions{
				GOOS:       "linux",
				Getenv:     func(string) string { return "" },
				Stat:       func(string) (fs.FileInfo, error) { return nil, os.ErrNotExist },
				Getuid:     func() int { return 1000 },
				IsWritable: func(string) bool { return false },
				UserCache:  func() (string, error) { return "/home/user/.cache", nil },
			},
			wantPath: filepath.Join("/home/user/.cache", "auto-review", "run"),
		},
		{
			name: "darwin-host-cache-default",
			opts: config.RuntimeDirOptions{
				GOOS:      "darwin",
				Getenv:    func(string) string { return "" },
				UserCache: func() (string, error) { return "/tmp/darwin-cache", nil },
			},
			wantPath: filepath.Join("/tmp/darwin-cache", "auto-review", "run"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := config.DefaultRuntimeDirWith(tc.opts); got != tc.wantPath {
				t.Fatalf("DefaultRuntimeDirWith = %q, want %q", got, tc.wantPath)
			}
		})
	}

	t.Setenv("AUTO_REVIEW_RUNTIME_DIR", "/tmp/env-runtime")
	if got := config.DefaultRuntimeDir(); got != "/tmp/env-runtime" {
		t.Fatalf("DefaultRuntimeDir env override = %q, want /tmp/env-runtime", got)
	}
}

func TestLoadDefaultsAndExplicitCIGateFalse(t *testing.T) {
	t.Setenv("AUTO_REVIEW_RUNTIME_DIR", "/tmp/rt-default")
	dir := t.TempDir()
	path := writeConfigFile(t, dir, "version: 2\n")

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load minimal config failed: %v", err)
	}
	if cfg.Version != 2 || cfg.Interval != "180s" || cfg.Concurrency != 2 || cfg.SlotsPerTick != 2 {
		t.Fatalf("unexpected top-level defaults: %+v", cfg)
	}
	if cfg.MemoryFloorMB != 1500 || cfg.ReviewMemoryMB != 1024 {
		t.Fatalf("unexpected memory defaults: floor=%d review=%d", cfg.MemoryFloorMB, cfg.ReviewMemoryMB)
	}
	if cfg.Secrets.Mode != "ram" || cfg.Secrets.RuntimeDir != "/tmp/rt-default" {
		t.Fatalf("unexpected secrets defaults: %+v", cfg.Secrets)
	}
	if cfg.Defaults.Forge != "github" || cfg.Defaults.Tracker != "github-issues" ||
		cfg.Defaults.Harness != "claude-code" || cfg.Defaults.Model != "sonnet" {
		t.Fatalf("unexpected adapter defaults: %+v", cfg.Defaults)
	}
	if cfg.Defaults.PlanOver != 1500 || cfg.Defaults.PlanOverFiles != 40 ||
		cfg.Defaults.ReadBudget != 150000 || cfg.Defaults.Timeout != "900s" ||
		cfg.Defaults.CheckRunName != "auto-review" {
		t.Fatalf("unexpected budget/timeout defaults: %+v", cfg.Defaults)
	}
	if cfg.Defaults.CIGate == nil || !*cfg.Defaults.CIGate {
		t.Fatalf("expected ci_gate default true, got %v", cfg.Defaults.CIGate)
	}
	if len(cfg.Defaults.SkipLabels) != 1 || cfg.Defaults.SkipLabels[0] != "no-review" {
		t.Fatalf("expected skip_labels [no-review], got %v", cfg.Defaults.SkipLabels)
	}

	customPath := writeConfigFile(t, t.TempDir(), "version: 2\nconcurrency: 4\ndefaults:\n  ci_gate: false\n")
	customCfg, err := config.Load(customPath)
	if err != nil {
		t.Fatalf("Load custom config failed: %v", err)
	}
	if customCfg.SlotsPerTick != 4 {
		t.Fatalf("expected slots_per_tick to default to concurrency 4, got %d", customCfg.SlotsPerTick)
	}
	if customCfg.Defaults.CIGate == nil || *customCfg.Defaults.CIGate {
		t.Fatalf("expected explicit ci_gate=false to be preserved")
	}
}

func TestMissingDefaultVsExplicitConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")

	if _, err := config.Load(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load missing expected os.ErrNotExist, got %v", err)
	}
	if _, err := config.LoadOrDefault(missing, true); err == nil {
		t.Fatalf("LoadOrDefault explicit missing must fail")
	}

	cfg, err := config.LoadOrDefault(missing, false)
	if err != nil {
		t.Fatalf("LoadOrDefault absent default failed: %v", err)
	}
	if cfg.Version != 2 || len(cfg.Repos) != 0 || cfg.Interval != "180s" || cfg.Concurrency != 2 {
		t.Fatalf("LoadOrDefault returned unexpected defaults: %+v", cfg)
	}

	invalidDefault := writeConfigFile(t, t.TempDir(), "version: 2\nunknown_key: true\n")
	if _, err := config.LoadOrDefault(invalidDefault, false); err == nil {
		t.Fatalf("LoadOrDefault must fail fast on invalid YAML even when not explicit")
	}
}

func TestStrictKnownFieldsRejection(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "top-level-unknown",
			yaml: "version: 2\nunknown_top: true\n",
		},
		{
			name: "secrets-unknown",
			yaml: "version: 2\nsecrets:\n  mode: ram\n  extra_secret_field: 1\n",
		},
		{
			name: "auth-unknown",
			yaml: "version: 2\nauth:\n  gh:\n    kind: github-pat\n    token_secret: pat\n    bogus: 1\n",
		},
		{
			name: "defaults-unknown",
			yaml: "version: 2\ndefaults:\n  typo_model: opus\n",
		},
		{
			name: "repo-unknown",
			yaml: "version: 2\nrepos:\n  - repo: acme/api\n    unknown_repo_opt: true\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfigFile(t, t.TempDir(), tc.yaml)
			_, err := config.Load(path)
			if err == nil {
				t.Fatalf("expected unknown field error for %s", tc.name)
			}
			if !errors.Is(err, model.ErrConfigInvalid) {
				t.Fatalf("expected ErrConfigInvalid, got %v", err)
			}
		})
	}
}

func TestRejectLiteralSecrets(t *testing.T) {
	// Construct secret patterns dynamically so scripts/scan.py never sees literal tokens or PEM markers.
	pemHeader := "-----BEGIN " + "PRIVATE KEY-----"
	pemRSAHeader := "-----BEGIN RSA " + "PRIVATE KEY-----"
	cases := []struct {
		name   string
		secret string
	}{
		{"ghp", "gh" + "p_" + strings.Repeat("a", 36)},
		{"github_pat", "github_" + "pat_" + strings.Repeat("b", 24)},
		{"sk_ant", "sk-" + "ant-" + strings.Repeat("c", 22)},
		{"lin_api", "lin_" + "api_" + strings.Repeat("d", 20)},
		{"lin_oauth", "lin_" + "oauth_" + strings.Repeat("e", 20)},
		{"pem_pkcs8", pemHeader + "abc"},
		{"pem_pkcs1", pemRSAHeader + "abc"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "version: 2\nauth:\n  gh:\n    kind: github-pat\n    token_secret: " + tc.secret + "\n"
			path := writeConfigFile(t, t.TempDir(), body)
			_, err := config.Load(path)
			if err == nil {
				t.Fatalf("expected literal secret rejection for %s", tc.name)
			}
			if !errors.Is(err, model.ErrConfigInvalid) {
				t.Fatalf("expected ErrConfigInvalid, got %v", err)
			}
		})
	}
}

func TestConfigValidationRules(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{
			name:    "invalid-version-1",
			yaml:    "version: 1\n",
			wantErr: true,
		},
		{
			name:    "invalid-secrets-mode",
			yaml:    "version: 2\nsecrets:\n  mode: disk\n",
			wantErr: true,
		},
		{
			name:    "negative-concurrency",
			yaml:    "version: 2\nconcurrency: -1\n",
			wantErr: true,
		},
		{
			name:    "zero-interval",
			yaml:    "version: 2\ninterval: 0s\n",
			wantErr: true,
		},
		{
			name:    "github-app-missing-app-id",
			yaml:    "version: 2\nauth:\n  app:\n    kind: github-app\n    installation_id: 2\n    private_key_secret: app-key\n",
			wantErr: true,
		},
		{
			name:    "github-app-missing-installation-id",
			yaml:    "version: 2\nauth:\n  app:\n    kind: github-app\n    app_id: 1\n    private_key_secret: app-key\n",
			wantErr: false,
		},
		{
			name:    "github-app-zero-installation-id",
			yaml:    "version: 2\nauth:\n  app:\n    kind: github-app\n    app_id: 1\n    installation_id: 0\n    private_key_secret: app-key\n",
			wantErr: false,
		},
		{
			name:    "github-app-negative-installation-id",
			yaml:    "version: 2\nauth:\n  app:\n    kind: github-app\n    app_id: 1\n    installation_id: -7\n    private_key_secret: app-key\n",
			wantErr: true,
		},
		{
			name:    "github-app-positive-installation-id",
			yaml:    "version: 2\nauth:\n  app:\n    kind: github-app\n    app_id: 1\n    installation_id: 2\n    private_key_secret: app-key\n",
			wantErr: false,
		},
		{
			name: "github-app-multi-profile-mixed-pat",
			yaml: `version: 2
auth:
  app_auto:
    kind: github-app
    app_id: 10
    private_key_secret: app-key-1
  app_pinned:
    kind: github-app
    app_id: 11
    installation_id: 22
    private_key_secret: app-key-2
  pat_repo:
    kind: github-pat
    token_secret: gh-pat
defaults:
  forge_auth: app_auto
  tracker: github-issues
repos:
  - repo: acme/api
  - repo: other/lib
    forge_auth: app_pinned
  - repo: example/service
    forge_auth: pat_repo
`,
			wantErr: false,
		},
		{
			name:    "github-app-missing-key-secret",
			yaml:    "version: 2\nauth:\n  app:\n    kind: github-app\n    app_id: 1\n    installation_id: 2\n",
			wantErr: true,
		},
		{
			name:    "github-pat-missing-token-secret",
			yaml:    "version: 2\nauth:\n  pat:\n    kind: github-pat\n",
			wantErr: true,
		},
		{
			name:    "publish-check-run-with-github-pat-defaults",
			yaml:    "version: 2\nauth:\n  pat:\n    kind: github-pat\n    token_secret: gh-pat\ndefaults:\n  forge_auth: pat\n  publish_check_run: true\n",
			wantErr: true,
		},
		{
			name:    "publish-check-run-with-github-pat-repo",
			yaml:    "version: 2\nauth:\n  pat:\n    kind: github-pat\n    token_secret: gh-pat\nrepos:\n  - repo: acme/api\n    forge_auth: pat\n    publish_check_run: true\n",
			wantErr: true,
		},
		{
			name:    "github-issues-tracker-auth-fallback-pat",
			yaml:    "version: 2\nauth:\n  pat:\n    kind: github-pat\n    token_secret: gh-pat\ndefaults:\n  forge_auth: pat\n  tracker: github-issues\n",
			wantErr: false,
		},
		{
			name:    "publish-check-run-with-github-app-valid",
			yaml:    "version: 2\nauth:\n  app:\n    kind: github-app\n    app_id: 10\n    installation_id: 20\n    private_key_secret: app-key\ndefaults:\n  forge_auth: app\n  tracker: github-issues\n  publish_check_run: true\n",
			wantErr: false,
		},
		{
			name:    "broken-forge-auth-ref",
			yaml:    "version: 2\ndefaults:\n  forge_auth: missing-profile\n",
			wantErr: true,
		},
		{
			name:    "broken-repo-tracker-auth-ref",
			yaml:    "version: 2\nrepos:\n  - repo: acme/api\n    tracker: linear\n    tracker_auth: missing-linear\n",
			wantErr: true,
		},
		{
			name:    "small-model-without-small-under",
			yaml:    "version: 2\ndefaults:\n  small_model: haiku\n",
			wantErr: true,
		},
		{
			name:    "small-under-without-small-model",
			yaml:    "version: 2\ndefaults:\n  small_under: 100\n",
			wantErr: true,
		},
		{
			name:    "repo-small-model-without-small-under",
			yaml:    "version: 2\nrepos:\n  - repo: acme/api\n    small_model: haiku\n",
			wantErr: true,
		},
		{
			name:    "paired-small-model-valid",
			yaml:    "version: 2\ndefaults:\n  small_model: haiku\n  small_under: 120\n",
			wantErr: false,
		},
		{
			name:    "duplicate-repos",
			yaml:    "version: 2\nrepos:\n  - repo: acme/api\n  - repo: acme/api\n",
			wantErr: true,
		},
		{
			name:    "invalid-repo-slug",
			yaml:    "version: 2\nrepos:\n  - repo: not-a-slug\n",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfigFile(t, t.TempDir(), tc.yaml)
			_, err := config.Load(path)
			if tc.wantErr && err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected validation error for %s: %v", tc.name, err)
			}
		})
	}
}

func TestAtomicRepoMutations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "config.yaml")

	repos, err := config.RepoList(path, false)
	if err != nil || len(repos) != 0 {
		t.Fatalf("RepoList absent default = (%v, %v), want empty nil", repos, err)
	}
	if _, err := config.RepoList(path, true); err == nil {
		t.Fatalf("RepoList explicit missing must fail")
	}

	reviewAll := true
	cfg, err := config.RepoAdd(path, model.RepoConfig{
		Repo:      "acme/api",
		Model:     "opus",
		ReviewAll: &reviewAll,
	}, false)
	if err != nil {
		t.Fatalf("RepoAdd on absent config failed: %v", err)
	}
	if cfg.Version != 2 || len(cfg.Repos) != 1 || cfg.Repos[0].Repo != "acme/api" {
		t.Fatalf("unexpected config after RepoAdd: %+v", cfg)
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != "config.yaml" && !strings.HasSuffix(entry.Name(), ".lock") {
			t.Fatalf("unexpected leftover file after atomic write: %s", entry.Name())
		}
	}

	if _, err := config.RepoAdd(path, model.RepoConfig{Repo: "acme/api", Model: "sonnet"}, false); err == nil {
		t.Fatalf("expected duplicate RepoAdd error when update=false")
	}

	selfReview := true
	cfg, err = config.RepoAdd(path, model.RepoConfig{
		Repo:       "acme/api",
		Model:      "haiku",
		SelfReview: &selfReview,
	}, true)
	if err != nil {
		t.Fatalf("RepoAdd update=true failed: %v", err)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].Model != "haiku" || cfg.Repos[0].SelfReview == nil || !*cfg.Repos[0].SelfReview {
		t.Fatalf("unexpected updated repo: %+v", cfg.Repos)
	}

	cfg, err = config.RepoPause(path, "acme/api", "maintenance window")
	if err != nil {
		t.Fatalf("RepoPause failed: %v", err)
	}
	if !cfg.Repos[0].Paused || cfg.Repos[0].PausedReason != "maintenance window" {
		t.Fatalf("expected paused repo with reason, got %+v", cfg.Repos[0])
	}

	cfg, err = config.RepoResume(path, "acme/api")
	if err != nil {
		t.Fatalf("RepoResume failed: %v", err)
	}
	if cfg.Repos[0].Paused || cfg.Repos[0].PausedReason != "" {
		t.Fatalf("expected resumed repo with cleared reason, got %+v", cfg.Repos[0])
	}

	if _, err := config.RepoPause(path, "other/missing", "x"); err == nil {
		t.Fatalf("expected RepoPause on unknown repo to fail")
	}
	if _, err := config.RepoResume(path, "other/missing"); err == nil {
		t.Fatalf("expected RepoResume on unknown repo to fail")
	}

	listed, err := config.RepoList(path, true)
	if err != nil || len(listed) != 1 || listed[0].Repo != "acme/api" {
		t.Fatalf("RepoList got (%+v, %v)", listed, err)
	}
}
