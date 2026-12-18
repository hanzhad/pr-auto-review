package sandbox_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	assets "github.com/hanzhad/pr-auto-review"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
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

func hasSeq(args []string, seq ...string) bool {
	if len(seq) == 0 || len(args) < len(seq) {
		return false
	}
	for i := 0; i <= len(args)-len(seq); i++ {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

func TestDefaultAndEnsureMaterialRoot(t *testing.T) {
	fallbackParent := t.TempDir()
	cases := []struct {
		name     string
		opts     sandbox.MaterialRootOptions
		wantPath string
		checkDir bool
	}{
		{
			name: "env-override-wins",
			opts: sandbox.MaterialRootOptions{
				Getenv: func(k string) string {
					if k == "AUTO_REVIEW_MATERIAL_ROOT" {
						return "/tmp/custom-material"
					}
					return ""
				},
				Stat: func(string) (fs.FileInfo, error) {
					return fakeFileInfo{name: ".dockerenv"}, nil
				},
				UserCache: func() (string, error) { return "/tmp/host-cache", nil },
			},
			wantPath: "/tmp/custom-material",
		},
		{
			name: "container-dockerenv-default",
			opts: sandbox.MaterialRootOptions{
				Getenv: func(string) string { return "" },
				Stat: func(p string) (fs.FileInfo, error) {
					if p == "/.dockerenv" {
						return fakeFileInfo{name: ".dockerenv"}, nil
					}
					return nil, os.ErrNotExist
				},
				UserCache: func() (string, error) { return "/tmp/host-cache", nil },
			},
			wantPath: filepath.Join("/var", "cache", "auto-review-material"),
		},
		{
			name: "container-varlib-default",
			opts: sandbox.MaterialRootOptions{
				Getenv: func(string) string { return "" },
				Stat: func(p string) (fs.FileInfo, error) {
					if p == filepath.Join("/var", "lib", "auto-review") {
						return fakeFileInfo{name: "auto-review", dir: true}, nil
					}
					return nil, os.ErrNotExist
				},
				UserCache: func() (string, error) { return "/tmp/host-cache", nil },
			},
			wantPath: filepath.Join("/var", "cache", "auto-review-material"),
		},
		{
			name: "host-user-cache-dir",
			opts: sandbox.MaterialRootOptions{
				Getenv:    func(string) string { return "" },
				Stat:      func(string) (fs.FileInfo, error) { return nil, os.ErrNotExist },
				UserCache: func() (string, error) { return "/tmp/host-cache", nil },
			},
			wantPath: filepath.Join("/tmp/host-cache", "auto-review", "material"),
		},
		{
			name: "host-user-cache-unavailable-mkdirtemp-fallback",
			opts: sandbox.MaterialRootOptions{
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
			got := sandbox.DefaultMaterialRootWith(tc.opts)
			if tc.checkDir {
				if got == "" || !strings.HasPrefix(got, fallbackParent) {
					t.Fatalf("expected MkdirTemp fallback under %q, got %q", fallbackParent, got)
				}
				if info, err := os.Stat(got); err != nil || !info.IsDir() {
					t.Fatalf("fallback material root %q not created: %v", got, err)
				}
				return
			}
			if got != tc.wantPath {
				t.Fatalf("DefaultMaterialRootWith = %q, want %q", got, tc.wantPath)
			}
		})
	}

	envRoot := filepath.Join(t.TempDir(), "env-material")
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", envRoot)
	if got := sandbox.DefaultMaterialRoot(); got != envRoot {
		t.Fatalf("DefaultMaterialRoot = %q, want %q", got, envRoot)
	}

	ensured, err := sandbox.EnsureMaterialRoot("")
	if err != nil || ensured != envRoot {
		t.Fatalf("EnsureMaterialRoot(\"\") = (%q, %v), want (%q, nil)", ensured, err, envRoot)
	}
	info, err := os.Lstat(ensured)
	if err != nil {
		t.Fatalf("Lstat ensured root: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o755 {
		t.Fatalf("unexpected material root mode/type: %v", info.Mode())
	}

	// Existing 0700 directory is normalized to 0755 so uid 10002 can traverse it.
	tightDir := filepath.Join(t.TempDir(), "tight")
	if err := os.MkdirAll(tightDir, 0o700); err != nil {
		t.Fatalf("MkdirAll tightDir: %v", err)
	}
	if err := os.Chmod(tightDir, 0o700); err != nil {
		t.Fatalf("Chmod tightDir: %v", err)
	}
	if _, err := sandbox.EnsureMaterialRoot(tightDir); err != nil {
		t.Fatalf("EnsureMaterialRoot tightDir failed: %v", err)
	}
	if info, err := os.Lstat(tightDir); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("expected 0755 perms, got %v (err=%v)", info.Mode().Perm(), err)
	}

	// Symlink (including trailing slash) and regular file targets must be rejected.
	realTarget := t.TempDir()
	symlinkRoot := filepath.Join(t.TempDir(), "link-material")
	if err := os.Symlink(realTarget, symlinkRoot); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if _, err := sandbox.EnsureMaterialRoot(symlinkRoot); err == nil {
		t.Fatalf("expected EnsureMaterialRoot to reject symlink %q", symlinkRoot)
	}
	if _, err := sandbox.EnsureMaterialRoot(symlinkRoot + string(os.PathSeparator)); err == nil {
		t.Fatalf("expected EnsureMaterialRoot to reject trailing-slash symlink %q", symlinkRoot+string(os.PathSeparator))
	}

	fileRoot := filepath.Join(t.TempDir(), "file-material")
	if err := os.WriteFile(fileRoot, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := sandbox.EnsureMaterialRoot(fileRoot); err == nil {
		t.Fatalf("expected EnsureMaterialRoot to reject regular file %q", fileRoot)
	}
}

func TestPrepareMaterial(t *testing.T) {
	worktreeDir := filepath.Join(t.TempDir(), "worktree")
	materialRoot := filepath.Join(t.TempDir(), "material-root")
	externalDir := filepath.Join(t.TempDir(), "external-secret-dir")
	externalFile := filepath.Join(externalDir, "secret.txt")

	if err := os.MkdirAll(externalDir, 0o700); err != nil {
		t.Fatalf("MkdirAll externalDir: %v", err)
	}
	if err := os.WriteFile(externalFile, []byte("outside-secret\n"), 0o600); err != nil {
		t.Fatalf("WriteFile externalFile: %v", err)
	}
	if err := os.Chmod(externalDir, 0o700); err != nil {
		t.Fatalf("Chmod externalDir: %v", err)
	}

	// Normal source files with varied permissions.
	writeTreeFile := func(rel, content string, perm os.FileMode) {
		t.Helper()
		full := filepath.Join(worktreeDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), perm); err != nil {
			t.Fatalf("WriteFile %s: %v", rel, err)
		}
		if err := os.Chmod(full, perm); err != nil {
			t.Fatalf("Chmod %s: %v", rel, err)
		}
	}

	writeTreeFile("README.md", "# Demo\n", 0o600)
	writeTreeFile("src/app.go", "package main\n", 0o644)
	writeTreeFile("bin/tool.sh", "#!/bin/sh\necho ok\n", 0o755)
	writeTreeFile(".git/config", "[core]\n", 0o600)
	writeTreeFile(".git/HEAD", "ref: refs/heads/main\n", 0o644)

	// Instruction files/dirs and pre-existing .auto-review-* entries at root and nested.
	strippedEntries := []string{
		"CLAUDE.md",
		"CLAUDE.local.md",
		"AGENTS.md",
		"GEMINI.md",
		".mcp.json",
		".claude/settings.json",
		".gemini/settings.json",
		".agents/rule.md",
		".agent/rule.md",
		"_agents/rule.md",
		"_agent/rule.md",
		".auto-review-pr.md",
		".auto-review-diff.patch",
		".auto-review-history.md",
		".auto-review-planted/data.txt",
		"sub/CLAUDE.md",
		"sub/CLAUDE.local.md",
		"sub/AGENTS.md",
		"sub/GEMINI.md",
		"sub/.mcp.json",
		"sub/.claude/hook.sh",
		"sub/.gemini/cfg.json",
		"sub/.agents/rule.md",
		"sub/.agent/rule.md",
		"sub/_agents/rule.md",
		"sub/_agent/rule.md",
		"sub/.auto-review-leak.md",
	}
	for _, rel := range strippedEntries {
		writeTreeFile(rel, "untrusted\n", 0o644)
	}
	writeTreeFile("sub/keep.txt", "safe-nested\n", 0o600)

	// Symlinks inside worktree that must be skipped without dereferencing or chmodding targets.
	if err := os.Symlink(externalFile, filepath.Join(worktreeDir, "link-file")); err != nil {
		t.Fatalf("Symlink link-file: %v", err)
	}
	if err := os.Symlink(externalDir, filepath.Join(worktreeDir, "link-dir")); err != nil {
		t.Fatalf("Symlink link-dir: %v", err)
	}
	if err := os.Symlink(externalFile, filepath.Join(worktreeDir, "sub", "nested-link")); err != nil {
		t.Fatalf("Symlink nested-link: %v", err)
	}

	materialDir, cleanup, err := sandbox.PrepareMaterial(worktreeDir, materialRoot)
	if err != nil {
		t.Fatalf("PrepareMaterial failed: %v", err)
	}
	defer func() { _ = cleanup() }()

	if filepath.Dir(materialDir) != materialRoot {
		t.Fatalf("materialDir %q not directly under materialRoot %q", materialDir, materialRoot)
	}

	// Verify kept files have 0644 perms and dirs have 0755 perms.
	for _, dirRel := range []string{"", "src", "bin", "sub"} {
		p := materialDir
		if dirRel != "" {
			p = filepath.Join(materialDir, dirRel)
		}
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("Lstat dir %q: %v", p, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o755 {
			t.Fatalf("dir %q mode = %v, want 0755 dir", p, info.Mode())
		}
	}

	keptFiles := map[string]string{
		"README.md":    "# Demo\n",
		"src/app.go":   "package main\n",
		"bin/tool.sh":  "#!/bin/sh\necho ok\n",
		"sub/keep.txt": "safe-nested\n",
	}
	for rel, want := range keptFiles {
		p := filepath.Join(materialDir, rel)
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("Lstat file %q: %v", p, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o644 {
			t.Fatalf("file %q mode = %v, want 0644 regular file", p, info.Mode())
		}
		got, err := os.ReadFile(p)
		if err != nil || string(got) != want {
			t.Fatalf("ReadFile %q = (%q, %v), want %q", p, string(got), err, want)
		}
	}

	// Verify .git, instruction files/dirs, .auto-review-*, and symlinks are completely absent.
	absentEntries := append([]string{
		".git",
		".claude",
		".gemini",
		".agents",
		".agent",
		"_agents",
		"_agent",
		".auto-review-planted",
		"sub/.claude",
		"sub/.gemini",
		"sub/.agents",
		"sub/.agent",
		"sub/_agents",
		"sub/_agent",
		"link-file",
		"link-dir",
		"sub/nested-link",
	}, strippedEntries...)
	for _, rel := range absentEntries {
		p := filepath.Join(materialDir, rel)
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("forbidden/symlink entry %q unexpectedly present in materialDir (err=%v)", rel, err)
		}
	}

	// Verify symlink targets outside the worktree were neither dereferenced nor chmodded.
	if info, err := os.Lstat(externalFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("external symlink target file perms modified: %v (err=%v)", info.Mode().Perm(), err)
	}
	if info, err := os.Lstat(externalDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("external symlink target dir perms modified: %v (err=%v)", info.Mode().Perm(), err)
	}

	if err := cleanup(); err != nil {
		t.Fatalf("cleanup failed: %v", err)
	}
	if _, err := os.Lstat(materialDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("materialDir %q still exists after cleanup (err=%v)", materialDir, err)
	}
	if err := cleanup(); err != nil {
		t.Fatalf("second cleanup should be idempotent, got: %v", err)
	}
}

func TestBuildBwrapArgs(t *testing.T) {
	base := t.TempDir()
	homeDir := filepath.Join(base, "rv-home")
	materialDir := filepath.Join(base, "material")
	runtimeDir := filepath.Join(base, "runtime")
	userHome := filepath.Join(base, "user-home")
	for _, d := range []string{
		homeDir,
		materialDir,
		runtimeDir,
		filepath.Join(userHome, ".ssh"),
		filepath.Join(userHome, ".aws"),
		filepath.Join(userHome, ".config", "gh"),
		filepath.Join(userHome, ".gemini"),
		filepath.Join(userHome, ".claude"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", d, err)
		}
	}

	args := sandbox.BuildBwrapArgs(sandbox.BwrapOptions{
		HomeDir:     homeDir,
		MaterialDir: materialDir,
		RuntimeDir:  runtimeDir,
		UserHome:    userHome,
		Binary:      "/usr/local/bin/claude",
		Args:        []string{"-p", "review"},
	})

	maskedDirs := []string{
		runtimeDir,
		filepath.Join(userHome, ".ssh"),
		filepath.Join(userHome, ".aws"),
		filepath.Join(userHome, ".config", "gh"),
		filepath.Join(userHome, ".gemini"),
		filepath.Join(userHome, ".claude"),
	}
	requiredSeqs := [][]string{
		{"--ro-bind", "/", "/"},
		{"--dev", "/dev"},
		{"--proc", "/proc"},
		{"--tmpfs", "/tmp"},
		{"--bind", homeDir, homeDir},
		{"--ro-bind", materialDir, materialDir},
		{"--unshare-pid"},
		{"--die-with-parent"},
		{"--new-session"},
		{"--", "/usr/local/bin/claude", "-p", "review"},
	}
	for _, dir := range maskedDirs {
		requiredSeqs = append(requiredSeqs, []string{"--tmpfs", dir, "--chmod", "0000", dir})
	}
	for _, seq := range requiredSeqs {
		if !hasSeq(args, seq...) {
			t.Errorf("BuildBwrapArgs missing %v in %v", seq, args)
		}
	}
	if len(args) < 4 || !slices.Equal(args[len(args)-4:], []string{"--", "/usr/local/bin/claude", "-p", "review"}) {
		t.Errorf("BuildBwrapArgs tail = %v, want [-- /usr/local/bin/claude -p review]", args)
	}
}

func TestSandboxProfileAndBuildSandboxExecArgs(t *testing.T) {
	profile := string(assets.SandboxProfile)
	if strings.Contains(profile, `(param "CLONE")`) {
		t.Fatalf("reviewer.sb must omit (param \"CLONE\") so materialDir stays read-only")
	}
	for _, required := range []string{
		`(deny file-write*)`,
		`(subpath (param "SESSIONS"))`,
		`(subpath (param "TMPDIR"))`,
		`(deny file-read*`,
		`(subpath (param "TOKENS"))`,
		`(subpath (param "SSH"))`,
		`(subpath (param "AWS"))`,
		`(subpath (param "GH_CONFIG"))`,
		`(subpath (param "GEMINI"))`,
		`(subpath (param "CLAUDE"))`,
	} {
		if !strings.Contains(profile, required) {
			t.Errorf("reviewer.sb missing %q", required)
		}
	}

	rawBase := t.TempDir()
	base, err := filepath.EvalSymlinks(rawBase)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	homeDir := filepath.Join(base, "sessions")
	tmpDir := filepath.Join(homeDir, "tmp")
	runtimeDir := filepath.Join(base, "tokens")
	userHome := filepath.Join(base, "user-home")
	sshDir := filepath.Join(userHome, ".ssh")
	awsDir := filepath.Join(userHome, ".aws")
	ghDir := filepath.Join(userHome, ".config", "gh")
	geminiDir := filepath.Join(userHome, ".gemini")
	claudeDir := filepath.Join(userHome, ".claude")
	for _, d := range []string{homeDir, tmpDir, runtimeDir, sshDir, awsDir, ghDir, geminiDir, claudeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("MkdirAll %s: %v", d, err)
		}
	}
	profilePath := filepath.Join(base, "reviewer.sb")
	if err := os.WriteFile(profilePath, assets.SandboxProfile, 0o600); err != nil {
		t.Fatalf("WriteFile profile: %v", err)
	}

	args, err := sandbox.BuildSandboxExecArgs(sandbox.SandboxExecOptions{
		ProfilePath: profilePath,
		HomeDir:     homeDir + string(os.PathSeparator),
		TmpDir:      tmpDir + string(os.PathSeparator),
		RuntimeDir:  runtimeDir + string(os.PathSeparator),
		UserHome:    userHome + string(os.PathSeparator),
		Binary:      "/usr/local/bin/claude",
		Args:        []string{"-p", "review"},
	})
	if err != nil {
		t.Fatalf("BuildSandboxExecArgs failed: %v", err)
	}

	if !hasSeq(args, "-f", profilePath) {
		t.Errorf("BuildSandboxExecArgs missing -f %s in %v", profilePath, args)
	}
	for _, kv := range []string{
		"SESSIONS=" + homeDir,
		"TMPDIR=" + tmpDir,
		"TOKENS=" + runtimeDir,
		"SSH=" + sshDir,
		"AWS=" + awsDir,
		"GH_CONFIG=" + ghDir,
		"GEMINI=" + geminiDir,
		"CLAUDE=" + claudeDir,
	} {
		if !hasSeq(args, "-D", kv) {
			t.Errorf("BuildSandboxExecArgs missing -D %s in %v", kv, args)
		}
	}
	for _, a := range args {
		if strings.HasPrefix(a, "CLONE=") {
			t.Fatalf("BuildSandboxExecArgs must not pass CLONE parameter: %v", args)
		}
	}
	if !hasSeq(args, "/usr/local/bin/claude", "-p", "review") {
		t.Errorf("BuildSandboxExecArgs missing target binary and args in %v", args)
	}
}

func TestProbe(t *testing.T) {
	materialRoot := filepath.Join(t.TempDir(), "material")
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", materialRoot)

	res, err := sandbox.Probe(context.Background())
	if os.Geteuid() == 0 {
		if err != nil {
			t.Fatalf("Probe failed as root in container: %v", err)
		}
		if res.MaterialRoot != materialRoot {
			t.Fatalf("Probe MaterialRoot = %q, want %q", res.MaterialRoot, materialRoot)
		}
		if !res.SandboxOK || !res.CapsZero || res.UID != 10002 {
			t.Fatalf("expected real uid 10002 zero-capability probe success, got %+v", res)
		}
	} else if res.MaterialRoot != materialRoot {
		t.Fatalf("Probe MaterialRoot = %q, want %q (err=%v)", res.MaterialRoot, materialRoot, err)
	}

	t.Run("container_lacks_cap_setuid", func(t *testing.T) {
		for _, euid := range []int{0, 10001} {
			_, err := sandbox.ProbeWith(context.Background(), sandbox.ProbeOptions{
				MaterialRoot:    materialRoot,
				InsideContainer: func() bool { return true },
				Geteuid:         func() int { return euid },
				CapEff:          func() (uint64, error) { return 0x40, nil }, // CAP_SETGID only
			})
			if !errors.Is(err, model.ErrPerimeterFailed) {
				t.Fatalf("euid=%d expected ErrPerimeterFailed, got %v", euid, err)
			}
		}
	})

	t.Run("host_missing_bwrap_reports_unverified", func(t *testing.T) {
		res, err := sandbox.ProbeWith(context.Background(), sandbox.ProbeOptions{
			MaterialRoot:    materialRoot,
			InsideContainer: func() bool { return false },
			Geteuid:         func() int { return 1000 },
			LookPath:        func(string) (string, error) { return "", exec.ErrNotFound },
		})
		if err != nil {
			t.Fatalf("expected non-fatal host probe result, got err=%v", err)
		}
		if res.MaterialRoot != materialRoot || res.SandboxOK {
			t.Fatalf("unexpected host probe result: %+v", res)
		}
	})

	t.Run("symlink_material_root_rejected", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "mat-link")
		if err := os.Symlink(t.TempDir(), link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		if _, err := sandbox.ProbeWith(context.Background(), sandbox.ProbeOptions{
			MaterialRoot: link,
		}); err == nil {
			t.Fatalf("expected ProbeWith to reject symlinked material root")
		}
	})
}
