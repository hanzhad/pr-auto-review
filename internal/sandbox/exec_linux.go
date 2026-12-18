//go:build linux

package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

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
		k := exec.Command("/bin/sh", "-c", `kill -KILL -- "-$1" 2>/dev/null || true`, "kill-rv", strconv.Itoa(cmd.Process.Pid))
		k.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: reviewerUID, Gid: reviewerGID, Groups: []uint32{}}}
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
