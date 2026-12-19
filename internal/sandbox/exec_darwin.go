//go:build darwin

package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	assets "github.com/hanzhad/pr-auto-review"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func defaultStatUID(fs.FileInfo) (uint32, bool) { return 0, false }
func defaultCheckHomeAsRV(string) error         { return errors.New("container mode unsupported on darwin") }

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

func runSandbox(ctx context.Context, req RunRequest) (RunResult, error) {
	if isInsideContainer() {
		return RunResult{}, fmt.Errorf("%w: container mode unsupported on darwin", model.ErrPerimeterFailed)
	}
	sbExec, err := exec.LookPath("sandbox-exec")
	if err != nil {
		return RunResult{}, fmt.Errorf("%w: %w", model.ErrPerimeterFailed, err)
	}
	profDir, err := os.MkdirTemp("", "auto-review-sb-*")
	if err != nil {
		return RunResult{}, err
	}
	defer func() { _ = os.RemoveAll(profDir) }()
	profileFile := filepath.Join(profDir, "reviewer.sb")
	userHome, _ := os.UserHomeDir()
	args, bErr := BuildSandboxExecArgs(SandboxExecOptions{
		ProfilePath: profileFile, HomeDir: req.HomeDir, TmpDir: filepath.Join(req.HomeDir, "tmp"),
		RuntimeDir: cmp.Or(req.RuntimeDir, filepath.Join(profDir, "tokens")), UserHome: cmp.Or(userHome, req.HomeDir), Binary: req.Binary, Args: req.Args,
	})
	if err := cmp.Or(os.WriteFile(profileFile, assets.SandboxProfile, 0o600), bErr); err != nil {
		return RunResult{}, fmt.Errorf("%w: %v", model.ErrPerimeterFailed, err)
	}
	return runLocalWrapped(ctx, req, sbExec, args)
}
