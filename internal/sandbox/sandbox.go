package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

const reviewerUID, reviewerGID = 10002, 10002

type Runner interface {
	Run(context.Context, RunRequest) (RunResult, error)
}
type RunnerFunc func(context.Context, RunRequest) (RunResult, error)

func (f RunnerFunc) Run(ctx context.Context, req RunRequest) (RunResult, error) { return f(ctx, req) }

type SeedFile struct {
	RelPath string
	Content []byte
	Mode    uint32
}
type RunRequest struct {
	WorkDir, MaterialDir, HomeDir, RuntimeDir, Binary string
	Args, ExtraEnv, StripEnv                          []string
	SeedFiles                                         map[string]SeedFile
	HarvestFiles                                      []string
	HarvestMaxBytes                                   int64
}
type RunResult struct {
	Stdout, Stderr []byte
	ExitCode       int
	Harvested      map[string][]byte
}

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
type HomeCheckOptions struct {
	Lstat           func(string) (fs.FileInfo, error)
	InsideContainer func() bool
	Geteuid         func() int
	StatUID         func(fs.FileInfo) (uint32, bool)
	CheckAsRV       func(string) error
}

func CheckHomeDir(homeDir string) error { return CheckHomeDirWith(homeDir, HomeCheckOptions{}) }
func CheckHomeDirWith(homeDir string, opts HomeCheckOptions) error {
	lstat := os.Lstat
	if opts.Lstat != nil {
		lstat = opts.Lstat
	}
	if info, err := lstat(homeDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("%w: invalid home %q", model.ErrPerimeterFailed, homeDir)
		}
		return nil
	} else if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if !errors.Is(err, os.ErrPermission) || (opts.InsideContainer == nil && !isInsideContainer()) || (opts.InsideContainer != nil && !opts.InsideContainer()) || (opts.Geteuid == nil && os.Geteuid() != 10001) || (opts.Geteuid != nil && opts.Geteuid() != 10001) {
		return fmt.Errorf("%w: invalid home %q: %v", model.ErrPerimeterFailed, homeDir, err)
	}
	statUID, checkRV := defaultStatUID, defaultCheckHomeAsRV
	if opts.StatUID != nil {
		statUID = opts.StatUID
	}
	if opts.CheckAsRV != nil {
		checkRV = opts.CheckAsRV
	}
	if pInfo, pErr := lstat(filepath.Dir(homeDir)); pErr != nil || pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() || pInfo.Mode().Perm() != 0o700 {
		return fmt.Errorf("%w: invalid home parent %q: %v", model.ErrPerimeterFailed, homeDir, pErr)
	} else if uid, ok := statUID(pInfo); !ok || uid != reviewerUID {
		return fmt.Errorf("%w: invalid home parent owner %q", model.ErrPerimeterFailed, homeDir)
	} else if err := checkRV(homeDir); err != nil {
		return fmt.Errorf("%w: invalid home %q: %v", model.ErrPerimeterFailed, homeDir, err)
	}
	return nil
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
	} else if dir, err := os.MkdirTemp("", "auto-review-material-*"); err == nil {
		return dir
	}
	return filepath.Join(os.TempDir(), "auto-review", "material")
}

func EnsureMaterialRoot(root string) (string, error) {
	if root == "" {
		root = DefaultMaterialRoot()
	}
	root = filepath.Clean(root)
	if info, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return root, errors.Join(os.MkdirAll(root, 0o755), os.Chmod(root, 0o755))
	} else if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("invalid material root %q: %v", root, err)
	} else if info.Mode().Perm() != 0o755 {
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
			} else if info.Mode().IsRegular() {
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
		} else {
			return dest, sync.OnceValue(func() error { return os.RemoveAll(dest) }), nil
		}
	}
	_ = os.RemoveAll(dest)
	return "", nil, err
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
			args = append(args, "--tmpfs", dir, "--chmod", "0000", dir)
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
	if profile, err := canonicalPath(opts.ProfilePath); err != nil {
		return nil, err
	} else if uh, err := canonicalPath(opts.UserHome); err != nil {
		return nil, err
	} else {
		args := []string{"-f", profile}
		for _, kv := range [][2]string{
			{"SESSIONS", opts.HomeDir}, {"TMPDIR", opts.TmpDir}, {"TOKENS", opts.RuntimeDir},
			{"SSH", filepath.Join(uh, ".ssh")}, {"AWS", filepath.Join(uh, ".aws")},
			{"GH_CONFIG", filepath.Join(uh, ".config", "gh")}, {"GEMINI", filepath.Join(uh, ".gemini")}, {"CLAUDE", filepath.Join(uh, ".claude")},
		} {
			if p, err := canonicalPath(kv[1]); err != nil {
				return nil, err
			} else {
				args = append(args, "-D", kv[0]+"="+p)
			}
		}
		return append(append(args, opts.Binary), opts.Args...), nil
	}
}

func canonicalPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("path is empty")
	}
	if p, err := filepath.Abs(filepath.Clean(raw)); err != nil {
		return "", err
	} else if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(r), nil
	} else if !errors.Is(err, os.ErrNotExist) || filepath.Dir(p) == p {
		return p, err
	} else if parent, err := canonicalPath(filepath.Dir(p)); err != nil {
		return "", err
	} else {
		return filepath.Join(parent, filepath.Base(p)), nil
	}
}

func Probe(ctx context.Context) (ProbeResult, error) { return ProbeWith(ctx, ProbeOptions{}) }

func isInsideContainer() bool {
	_, e1 := os.Stat("/.dockerenv")
	_, e2 := os.Stat("/run/.containerenv")
	return e1 == nil || e2 == nil
}

func ProbeWith(ctx context.Context, opts ProbeOptions) (ProbeResult, error) {
	mr, err := EnsureMaterialRoot(opts.MaterialRoot)
	if err != nil {
		return ProbeResult{}, err
	}
	inside := opts.InsideContainer != nil && opts.InsideContainer()
	if opts.InsideContainer == nil {
		inside = isInsideContainer()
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

func Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if ctx = cmp.Or(ctx, context.Background()); ctx.Err() != nil {
		return RunResult{}, ctx.Err()
	}
	if strings.TrimSpace(req.Binary) == "" || strings.TrimSpace(req.HomeDir) == "" || strings.TrimSpace(req.WorkDir) == "" {
		return RunResult{}, fmt.Errorf("%w: missing field", model.ErrPerimeterFailed)
	}
	req.HomeDir, req.WorkDir, req.MaterialDir = filepath.Clean(req.HomeDir), filepath.Clean(req.WorkDir), filepath.Clean(cmp.Or(req.MaterialDir, req.WorkDir))
	for _, d := range []string{req.WorkDir, req.MaterialDir} {
		if info, err := os.Lstat(d); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return RunResult{}, fmt.Errorf("%w: invalid dir %q", model.ErrPerimeterFailed, d)
		}
	}
	if err := CheckHomeDir(req.HomeDir); err != nil {
		return RunResult{}, err
	}
	if req.HarvestMaxBytes <= 0 {
		req.HarvestMaxBytes = 65536
	}
	seeds := make(map[string]SeedFile, len(req.SeedFiles))
	for k, sf := range req.SeedFiles {
		rel, err := cleanRelPath(cmp.Or(sf.RelPath, k))
		if err != nil {
			return RunResult{}, err
		}
		sf.RelPath, sf.Mode = rel, cmp.Or(sf.Mode, uint32(0o600))
		seeds[rel] = sf
	}
	req.SeedFiles = seeds
	for i, h := range req.HarvestFiles {
		var err error
		if req.HarvestFiles[i], err = cleanRelPath(h); err != nil {
			return RunResult{}, err
		}
	}
	return runSandbox(ctx, req)
}

func cleanRelPath(raw string) (string, error) {
	if c := path.Clean(raw); raw != "" && !strings.HasPrefix(raw, "/") && !strings.ContainsAny(raw, "\\\x00\r\n\t") && c != "." && c != ".." && !strings.HasPrefix(c, "../") && !strings.HasPrefix(c, "/") {
		return c, nil
	}
	return "", fmt.Errorf("%w: invalid path %q", model.ErrPerimeterFailed, raw)
}

func buildRunEnv(homeDir string, extraEnv, stripEnv []string) []string {
	env := []string{"PATH=" + cmp.Or(os.Getenv("PATH"), "/usr/local/bin:/usr/bin:/bin"), "LANG=" + cmp.Or(os.Getenv("LANG"), "C.UTF-8"), "LC_ALL=" + cmp.Or(os.Getenv("LC_ALL"), "C.UTF-8")}
	for _, kv := range extraEnv {
		if k, _, ok := strings.Cut(kv, "="); ok && k != "HOME" && k != "TMPDIR" && !slices.Contains(stripEnv, k) {
			env = append(env, kv)
		}
	}
	return append(env, "HOME="+homeDir, "TMPDIR="+filepath.Join(homeDir, "tmp"))
}

func noSymlinkTarget(root, rel string) (string, bool) {
	cur := root
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		if info, err := os.Lstat(cur); (err == nil && info.Mode()&os.ModeSymlink != 0) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
			return "", false
		}
	}
	return cur, true
}

func runLocalWrapped(ctx context.Context, req RunRequest, wrapperBin string, wrapperArgs []string) (RunResult, error) {
	defer func() { _ = os.RemoveAll(req.HomeDir) }()
	if err := errors.Join(os.MkdirAll(filepath.Join(req.HomeDir, "tmp"), 0o700), os.Chmod(req.HomeDir, 0o700), os.Chmod(filepath.Join(req.HomeDir, "tmp"), 0o700)); err != nil {
		return RunResult{}, err
	}
	for _, sf := range req.SeedFiles {
		if t, ok := noSymlinkTarget(req.HomeDir, sf.RelPath); !ok {
			return RunResult{}, fmt.Errorf("%w: symlink %q", model.ErrPerimeterFailed, sf.RelPath)
		} else if err := errors.Join(os.MkdirAll(filepath.Dir(t), 0o700), os.WriteFile(t, sf.Content, fs.FileMode(sf.Mode)), os.Chmod(t, fs.FileMode(sf.Mode))); err != nil {
			return RunResult{}, err
		}
	}
	res, runErr := execSandboxed(ctx, req, nil, wrapperBin, wrapperArgs)
	res.Harvested = map[string][]byte{}
	for _, rel := range req.HarvestFiles {
		p, ok := noSymlinkTarget(req.HomeDir, rel)
		if info, err := os.Lstat(p); ok && err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
			if f, err := os.Open(p); err == nil {
				if d, err := io.ReadAll(io.LimitReader(f, req.HarvestMaxBytes)); err == nil {
					res.Harvested[rel] = d
				}
				_ = f.Close()
			}
		}
	}
	return res, runErr
}

func execSandboxed(ctx context.Context, req RunRequest, cred *syscall.Credential, bin string, args []string) (RunResult, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.WaitDelay, cmd.Env, cmd.Stdout, cmd.Stderr = req.WorkDir, 2*time.Second, buildRunEnv(req.HomeDir, req.ExtraEnv, req.StripEnv), &stdout, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred, Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		} else if cred == nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		k := exec.Command("/bin/sh", "-c", `kill -KILL "-$1" 2>/dev/null || true`, "kill-rv", fmt.Sprint(cmd.Process.Pid))
		k.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
		return k.Run()
	}
	runErr := cmd.Run()
	res := RunResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if runErr != nil {
		res.ExitCode = -1
		if ee := (*exec.ExitError)(nil); errors.As(runErr, &ee) {
			res.ExitCode = ee.ExitCode()
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			runErr = fmt.Errorf("%w: %v", ctxErr, runErr)
		}
	}
	return res, runErr
}
