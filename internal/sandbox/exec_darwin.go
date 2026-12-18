//go:build darwin

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	assets "github.com/hanzhad/pr-auto-review"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func defaultCapEff() (uint64, error) { return 0, errors.New("linux caps unavailable on darwin") }

func probeContainer(context.Context, string) (ProbeResult, error) {
	return ProbeResult{}, fmt.Errorf("%w: container mode unsupported on darwin", model.ErrPerimeterFailed)
}

func probeHost(ctx context.Context, materialRoot string, lookPath func(string) (string, error)) (ProbeResult, error) {
	if sbExec, err := lookPath("sandbox-exec"); err != nil {
		return ProbeResult{MaterialRoot: materialRoot, SandboxOK: false, Mode: "unverified", Detail: "sandbox-exec not found"}, nil
	} else if env, err := prepareHostProbe(materialRoot); err != nil {
		return ProbeResult{}, err
	} else {
		defer env.cleanup()
		profileFile := filepath.Join(env.base, "reviewer.sb")
		if err := os.WriteFile(profileFile, assets.SandboxProfile, 0o600); err != nil {
			return ProbeResult{}, err
		} else if args, err := BuildSandboxExecArgs(SandboxExecOptions{
			ProfilePath: profileFile, HomeDir: env.home, TmpDir: env.tmp, RuntimeDir: env.rt, UserHome: env.userHome,
			Binary: "/bin/sh", Args: []string{"-c", `! cat "$1" >/dev/null 2>&1 && ! touch "$2/.probe-write" 2>/dev/null`, "sb-probe", env.secret, env.mat},
		}); err != nil {
			return ProbeResult{}, err
		} else if out, err := exec.CommandContext(ctx, sbExec, args...).CombinedOutput(); err != nil {
			return ProbeResult{MaterialRoot: materialRoot, SandboxOK: false, Mode: "sandbox-exec", Detail: strings.TrimSpace(string(out))}, nil
		}
		return ProbeResult{MaterialRoot: materialRoot, SandboxOK: true, UID: os.Geteuid(), Mode: "sandbox-exec"}, nil
	}
}
