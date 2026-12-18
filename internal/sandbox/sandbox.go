package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

const reviewerUID, reviewerGID = 10002, 10002

var strippedNames = map[string]bool{
	"CLAUDE.md": true, "CLAUDE.local.md": true, "AGENTS.md": true, "GEMINI.md": true,
	".mcp.json": true, ".claude": true, ".gemini": true, ".agents": true, ".agent": true, "_agents": true, "_agent": true,
}

type MaterialRootOptions struct {
	Getenv    func(string) string
	Stat      func(string) (fs.FileInfo, error)
	UserCache func() (string, error)
}
type BwrapOptions struct {
	HomeDir, MaterialDir, RuntimeDir, UserHome, Binary string
	Args                                               []string
}
type SandboxExecOptions struct {
	ProfilePath, HomeDir, TmpDir, RuntimeDir, UserHome, Binary string
	Args                                                       []string
}
type ProbeOptions struct {
	MaterialRoot    string
	InsideContainer func() bool
	Geteuid         func() int
	CapEff          func() (uint64, error)
	LookPath        func(string) (string, error)
}
type ProbeResult struct {
	MaterialRoot string `json:"material_root"`
	SandboxOK    bool   `json:"sandbox_ok"`
	CapsZero     bool   `json:"caps_zero"`
	UID          int    `json:"uid"`
	Mode         string `json:"mode"`
	Detail       string `json:"detail,omitempty"`
}

func DefaultMaterialRoot() string { return DefaultMaterialRootWith(MaterialRootOptions{}) }

func DefaultMaterialRootWith(opts MaterialRootOptions) string {
	getenv, stat, cache := opts.Getenv, opts.Stat, opts.UserCache
	if getenv == nil {
		getenv = os.Getenv
	}
	if stat == nil {
		stat = os.Stat
	}
	if cache == nil {
		cache = os.UserCacheDir
	}
	if v := getenv("AUTO_REVIEW_MATERIAL_ROOT"); v != "" {
		return v
	}
	for _, p := range []string{"/.dockerenv", filepath.Join("/var", "lib", "auto-review")} {
		if info, err := stat(p); err == nil && info != nil && (p == "/.dockerenv" || info.IsDir()) {
			return filepath.Join("/var", "cache", "auto-review-material")
		}
	}
	if dir, err := cache(); err == nil && dir != "" {
		return filepath.Join(dir, "auto-review", "material")
	}
	if dir, err := os.MkdirTemp("", "auto-review-material-*"); err == nil {
		return dir
	}
	return filepath.Join(os.TempDir(), "auto-review", "material")
}

func EnsureMaterialRoot(root string) (string, error) {
	if root == "" {
		root = DefaultMaterialRoot()
	}
	if t := strings.TrimRight(root, string(os.PathSeparator)); t != "" {
		root = filepath.Clean(t)
	} else {
		root = string(os.PathSeparator)
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return root, errors.Join(os.MkdirAll(root, 0o755), os.Chmod(root, 0o755))
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("invalid material root %q: %v", root, err)
	}
	if info.Mode().Perm() != 0o755 {
		return root, os.Chmod(root, 0o755)
	}
	return root, nil
}

func PrepareMaterial(worktreeDir, materialRoot string) (string, func() error, error) {
	root, err := EnsureMaterialRoot(materialRoot)
	if err != nil {
		return "", nil, err
	}
	src := filepath.Clean(worktreeDir)
	if info, err := os.Lstat(src); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", nil, fmt.Errorf("invalid worktree %q: %v", src, err)
	}
	dest, err := os.MkdirTemp(root, "auto-review-material.*")
	if err != nil {
		return "", nil, err
	}
	if err = os.Chmod(dest, 0o755); err == nil {
		err = filepath.WalkDir(src, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil || p == src {
				return wErr
			}
			info, err := os.Lstat(p)
			if err != nil || info.Mode()&os.ModeSymlink != 0 {
				return err
			}
			if n := d.Name(); n == ".git" || strippedNames[n] || strings.HasPrefix(n, ".auto-review-") {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			rel, _ := filepath.Rel(src, p)
			dst := filepath.Join(dest, rel)
			if info.IsDir() {
				return errors.Join(os.MkdirAll(dst, 0o755), os.Chmod(dst, 0o755))
			}
			if info.Mode().IsRegular() {
				if data, rErr := os.ReadFile(p); rErr != nil {
					return rErr
				} else {
					return errors.Join(os.WriteFile(dst, data, 0o644), os.Chmod(dst, 0o644))
				}
			}
			return nil
		})
	}
	if err == nil {
		if _, gErr := os.Lstat(filepath.Join(dest, ".git")); !errors.Is(gErr, os.ErrNotExist) {
			err = errors.New("material directory contains .git")
		}
	}
	if err != nil {
		_ = os.RemoveAll(dest)
		return "", nil, err
	}
	var once sync.Once
	var cleanErr error
	return dest, func() error { once.Do(func() { cleanErr = os.RemoveAll(dest) }); return cleanErr }, nil
}

func BuildBwrapArgs(opts BwrapOptions) []string {
	args := []string{"--ro-bind", "/", "/", "--tmpfs", "/run", "--tmpfs", "/mnt", "--tmpfs", "/tmp"}
	if r, err := filepath.EvalSymlinks("/etc/resolv.conf"); err == nil && (strings.HasPrefix(r, "/run/") || strings.HasPrefix(r, "/mnt/")) {
		args = append(args, "--ro-bind", "/etc/resolv.conf", "/etc/resolv.conf")
	}
	args = append(args, "--dev", "/dev", "--proc", "/proc", "--unshare-pid", "--die-with-parent", "--new-session")
	for _, b := range [][2]string{{"--bind", opts.HomeDir}, {"--ro-bind", opts.MaterialDir}} {
		if b[1] != "" {
			args = append(args, b[0], b[1], b[1])
		}
	}
	mask := func(dir string) {
		if info, err := os.Lstat(dir); dir != "" && err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			args = append(args, "--tmpfs", dir, "--chmod", "0000")
		}
	}
	mask(opts.RuntimeDir)
	if opts.UserHome != "" {
		for _, sub := range []string{".ssh", ".aws", filepath.Join(".config", "gh"), ".gemini", ".claude"} {
			mask(filepath.Join(opts.UserHome, sub))
		}
	}
	return append(append(args, "--", opts.Binary), opts.Args...)
}

func BuildSandboxExecArgs(opts SandboxExecOptions) ([]string, error) {
	if strings.TrimSpace(opts.Binary) == "" {
		return nil, errors.New("sandbox-exec binary is required")
	}
	profile, err := canonicalPath(opts.ProfilePath)
	if err != nil {
		return nil, err
	}
	uh, err := canonicalPath(opts.UserHome)
	if err != nil {
		return nil, err
	}
	args := []string{"-f", profile}
	for _, kv := range [][2]string{
		{"SESSIONS", opts.HomeDir}, {"TMPDIR", opts.TmpDir}, {"TOKENS", opts.RuntimeDir},
		{"SSH", filepath.Join(uh, ".ssh")}, {"AWS", filepath.Join(uh, ".aws")},
		{"GH_CONFIG", filepath.Join(uh, ".config", "gh")}, {"GEMINI", filepath.Join(uh, ".gemini")}, {"CLAUDE", filepath.Join(uh, ".claude")},
	} {
		p, err := canonicalPath(kv[1])
		if err != nil {
			return nil, err
		}
		args = append(args, "-D", kv[0]+"="+p)
	}
	return append(append(args, opts.Binary), opts.Args...), nil
}

func canonicalPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("path is empty")
	}
	p, err := filepath.Abs(filepath.Clean(raw))
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(r), nil
	} else if !errors.Is(err, os.ErrNotExist) || filepath.Dir(p) == p {
		return p, err
	}
	parent, err := canonicalPath(filepath.Dir(p))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(p)), nil
}

func Probe(ctx context.Context) (ProbeResult, error) { return ProbeWith(ctx, ProbeOptions{}) }

func ProbeWith(ctx context.Context, opts ProbeOptions) (ProbeResult, error) {
	mr, err := EnsureMaterialRoot(opts.MaterialRoot)
	if err != nil {
		return ProbeResult{}, err
	}
	inside := opts.InsideContainer != nil && opts.InsideContainer()
	if opts.InsideContainer == nil {
		_, e1 := os.Stat("/.dockerenv")
		_, e2 := os.Stat("/run/.containerenv")
		inside = e1 == nil || e2 == nil
	}
	if !inside {
		lp := exec.LookPath
		if opts.LookPath != nil {
			lp = opts.LookPath
		}
		return probeHost(ctx, mr, lp)
	}
	capFn, euidFn := defaultCapEff, os.Geteuid
	if opts.CapEff != nil {
		capFn = opts.CapEff
	}
	if opts.Geteuid != nil {
		euidFn = opts.Geteuid
	}
	if capEff, err := capFn(); err != nil {
		return ProbeResult{}, fmt.Errorf("%w: %v", model.ErrPerimeterFailed, err)
	} else if euid := euidFn(); (euid == 0 || euid == 10001) && (capEff&0xc0) != 0xc0 {
		return ProbeResult{}, fmt.Errorf("%w: missing CAP_SETUID|CAP_SETGID (%#x)", model.ErrPerimeterFailed, capEff)
	}
	return probeContainer(ctx, mr)
}

type hostProbeEnv struct {
	base, home, tmp, rt, userHome, secret, mat string
	cleanup                                    func()
}

func prepareHostProbe(materialRoot string) (e hostProbeEnv, err error) {
	if e.base, err = os.MkdirTemp("", "auto-review-host-probe-*"); err != nil {
		return
	}
	e.home, e.tmp, e.rt, e.userHome, e.secret = filepath.Join(e.base, "home"), filepath.Join(e.base, "home", "tmp"), filepath.Join(e.base, "rt"), filepath.Join(e.base, "uh"), filepath.Join(e.base, "rt", "secret")
	src := filepath.Join(e.base, "src")
	if err = errors.Join(os.MkdirAll(src, 0o755), os.MkdirAll(e.tmp, 0o755), os.MkdirAll(e.rt, 0o755), os.MkdirAll(filepath.Join(e.userHome, ".ssh"), 0o755), os.WriteFile(e.secret, []byte("s"), 0o600), os.WriteFile(filepath.Join(src, "p.txt"), []byte("ok\n"), 0o644)); err == nil {
		var mc func() error
		if e.mat, mc, err = PrepareMaterial(src, materialRoot); err == nil {
			e.cleanup = func() { _ = mc(); _ = os.RemoveAll(e.base) }
			return
		}
	}
	_ = os.RemoveAll(e.base)
	return hostProbeEnv{}, err
}
