//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

func defaultStatUID(info fs.FileInfo) (uint32, bool) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Uid, true
	}
	return 0, false
}

func defaultCheckHomeAsRV(homeDir string) error {
	_, err := runRVHelper(nil, `[ ! -L "$1" ] && { [ ! -e "$1" ] || [ -d "$1" ]; }`, "check-home-rv", homeDir)
	return err
}

func defaultCapEff() (uint64, error) {
	raw, err := os.ReadFile("/proc/self/status")
	if err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if k, v, ok := strings.Cut(line, "CapEff:"); ok && k == "" {
				return strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			}
		}
		err = fmt.Errorf("%w: CapEff missing", model.ErrPerimeterFailed)
	}
	return 0, err
}

func probeContainer(ctx context.Context, materialRoot string) (ProbeResult, error) {
	env, err := prepareHostProbe(materialRoot)
	if err != nil {
		return ProbeResult{}, err
	}
	defer env.cleanup()
	base := os.TempDir()
	if info, err := os.Lstat(filepath.Join("/home", "rv")); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == reviewerUID {
			base = filepath.Join("/home", "rv")
		}
	}
	const script = `d=$(mktemp -d "$1/auto-review-rv-XXXXXX") || exit 1; trap 'rm -rf -- "$d"' EXIT; chmod 0700 "$d" && mkdir -p "$d/tmp" && chmod 0700 "$d/tmp"; export HOME="$d" TMPDIR="$d/tmp"; if touch "$2/.probe-write" 2>/dev/null; then rm -f "$2/.probe-write"; exit 1; fi; cat /proc/self/status`
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script, "probe-rv", base, env.mat)
	cmd.Dir, cmd.WaitDelay = base, 2*time.Second
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: reviewerUID, Gid: reviewerGID, Groups: []uint32{}}, Setpgid: true}
	cmd.Cancel = func() error {
		k := exec.Command("/bin/sh", "-c", `kill -KILL "-$1" 2>/dev/null || true`, "kill-rv", strconv.Itoa(cmd.Process.Pid))
		k.SysProcAttr = &syscall.SysProcAttr{Credential: rvCred}
		return k.Run()
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ProbeResult{}, fmt.Errorf("%w: uid 10002 probe: %v (%s)", model.ErrPerimeterFailed, err, strings.TrimSpace(string(out)))
	}
	for _, want := range []string{"Uid:\t10002\t10002\t10002\t10002", "CapInh:\t0000000000000000", "CapPrm:\t0000000000000000", "CapEff:\t0000000000000000", "CapAmb:\t0000000000000000"} {
		if !strings.Contains(string(out), want) {
			return ProbeResult{}, fmt.Errorf("%w: missing %q", model.ErrPerimeterFailed, want)
		}
	}
	return ProbeResult{MaterialRoot: materialRoot, SandboxOK: true, CapsZero: true, UID: reviewerUID, Mode: "container_uid_10002"}, nil
}

func probeHost(ctx context.Context, materialRoot string, lookPath func(string) (string, error)) (ProbeResult, error) {
	if bwrapPath, err := lookPath("bwrap"); err != nil {
		return ProbeResult{MaterialRoot: materialRoot, SandboxOK: false, Mode: "unverified", Detail: "bwrap not found"}, nil
	} else if env, err := prepareHostProbe(materialRoot); err != nil {
		return ProbeResult{}, err
	} else {
		defer env.cleanup()
		args := BuildBwrapArgs(BwrapOptions{
			HomeDir: env.home, MaterialDir: env.mat, RuntimeDir: env.rt, UserHome: env.userHome,
			Binary: "/bin/sh", Args: []string{"-c", `test ! -e "$1" && ! touch "$2/.probe-write" 2>/dev/null`, "bwrap-probe", env.secret, env.mat},
		})
		if out, err := exec.CommandContext(ctx, bwrapPath, args...).CombinedOutput(); err != nil {
			return ProbeResult{MaterialRoot: materialRoot, SandboxOK: false, Mode: "bwrap", Detail: strings.TrimSpace(string(out))}, nil
		}
		return ProbeResult{MaterialRoot: materialRoot, SandboxOK: true, CapsZero: true, UID: os.Geteuid(), Mode: "bwrap"}, nil
	}
}

var rvCred = &syscall.Credential{Uid: reviewerUID, Gid: reviewerGID, Groups: []uint32{}}

func runRVHelper(stdin io.Reader, script string, args ...string) ([]byte, error) {
	cmd := exec.Command("/bin/sh", append([]string{"-c", script}, args...)...)
	cmd.Stdin, cmd.SysProcAttr = stdin, &syscall.SysProcAttr{Credential: rvCred}
	return cmd.Output()
}

const nosymSH = `ok(){ c="$h"; o="$IFS"; IFS=/; for x in $1; do c="$c/$x"; [ ! -L "$c" ] || { IFS="$o"; return 1; }; done; IFS="$o"; }`

// SandboxHarvestScript returns the shell script used by runSandbox to harvest files without following symlinks.
func SandboxHarvestScript() string {
	return "set -euf\nh=\"$1\"; m=\"$2\"; shift 2\n" + nosymSH + "\n" +
		`if [ ! -L "$h" ] && [ -d "$h" ]; then for l in "$@"; do p="$h/$l"; if ok "$l" && [ -f "$p" ]; then s=$(wc -c < "$p" | tr -d ' '); [ "$s" -le "$m" ] || s="$m"; printf '%s\t%s\n' "$l" "$s"; [ "$s" -eq 0 ] || head -c "$s" "$p"; fi; done; fi`
}

// SandboxCleanupScript returns the shell script used by runSandbox to remove a sandbox home directory without following symlinks.
func SandboxCleanupScript() string {
	return `h="$1"; if [ -L "$1" ]; then rm -f -- "$1"; elif [ ! -L "$h" ] && [ -d "$h" ]; then rm -rf -- "$h"/* "$h"/.[!.]* "$h"/..?* 2>/dev/null || true; rmdir -- "$h" 2>/dev/null || true; fi`
}

func runSandbox(ctx context.Context, req RunRequest) (RunResult, error) {
	if !isInsideContainer() {
		bwrapPath, err := exec.LookPath("bwrap")
		if err != nil {
			return RunResult{}, fmt.Errorf("%w: %w", model.ErrPerimeterFailed, err)
		}
		uh, _ := os.UserHomeDir()
		return runLocalWrapped(ctx, req, bwrapPath, BuildBwrapArgs(BwrapOptions{HomeDir: req.HomeDir, MaterialDir: req.MaterialDir, RuntimeDir: req.RuntimeDir, UserHome: uh, Binary: req.Binary, Args: req.Args}))
	}
	if capEff, err := defaultCapEff(); err != nil || ((os.Geteuid() == 0 || os.Geteuid() == 10001) && (capEff&0xc0) != 0xc0) {
		return RunResult{}, fmt.Errorf("%w: caps %#x: %v", model.ErrPerimeterFailed, capEff, err)
	}
	if os.Geteuid() == 0 {
		for _, p := range []string{req.WorkDir, req.MaterialDir, filepath.Dir(req.HomeDir)} {
			ensureTempTraversable(p)
		}
		if err := errors.Join(os.MkdirAll(req.HomeDir, 0o700), os.Chmod(req.HomeDir, 0o700), os.Chown(req.HomeDir, reviewerUID, reviewerGID)); err != nil {
			return RunResult{}, err
		}
	}
	defer func() {
		_, _ = runRVHelper(nil, SandboxCleanupScript(), "rm-rv", req.HomeDir)
		_ = os.RemoveAll(req.HomeDir)
	}()
	seedScript := "set -euf\numask 077\nh=\"$1\"\n[ ! -L \"$h\" ] && mkdir -p \"$h/tmp\" && chmod 0700 \"$h\" \"$h/tmp\"\n" + nosymSH + "\n" +
		`while IFS= read -r l && IFS= read -r m && IFS= read -r b; do ok "$l"; p="$h/$l"; mkdir -p "$(dirname "$p")"; [ -z "$b" ] && : > "$p" || printf %s "$b" | base64 -d > "$p"; chmod "$m" "$p"; done`
	var in bytes.Buffer
	for _, sf := range req.SeedFiles {
		fmt.Fprintf(&in, "%s\n%04o\n%s\n", sf.RelPath, sf.Mode, base64.StdEncoding.EncodeToString(sf.Content))
	}
	if _, err := runRVHelper(&in, seedScript, "seed-rv", req.HomeDir); err != nil {
		return RunResult{}, fmt.Errorf("%w: seed home: %v", model.ErrPerimeterFailed, err)
	}
	res, runErr := execSandboxed(ctx, req, rvCred, req.Binary, req.Args)
	if len(req.HarvestFiles) > 0 {
		if out, err := runRVHelper(nil, SandboxHarvestScript(), append([]string{"harvest-rv", req.HomeDir, strconv.FormatInt(req.HarvestMaxBytes, 10)}, req.HarvestFiles...)...); err == nil {
			res.Harvested = map[string][]byte{}
			for len(out) > 0 {
				nl := bytes.IndexByte(out, '\n')
				rel, szS, ok := strings.Cut(string(out[:max(nl, 0)]), "\t")
				sz, pErr := strconv.Atoi(szS)
				if nl < 0 || !ok || pErr != nil || sz < 0 || sz > len(out)-nl-1 {
					break
				}
				res.Harvested[rel], _ = io.ReadAll(io.LimitReader(bytes.NewReader(out[nl+1:nl+1+sz]), req.HarvestMaxBytes))
				out = out[nl+1+sz:]
			}
		}
	}
	return res, runErr
}

func ensureTempTraversable(target string) {
	tmp := filepath.Clean(os.TempDir())
	if rel, err := filepath.Rel(tmp, filepath.Clean(target)); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		for cur, p := tmp, strings.Split(rel, string(filepath.Separator)); len(p) > 0; p = p[1:] {
			cur = filepath.Join(cur, p[0])
			if info, err := os.Lstat(cur); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return
			} else if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == 0 {
				_ = os.Chmod(cur, info.Mode().Perm()|0o001)
			}
		}
	}
}
