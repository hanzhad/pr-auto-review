//go:build !linux && !darwin

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

func defaultStatUID(fs.FileInfo) (uint32, bool) { return 0, false }
func defaultCheckHomeAsRV(string) error         { return errors.New("container mode unsupported") }

func defaultCapEff() (uint64, error) { return 0, errors.New("linux caps unavailable on this platform") }

func probeContainer(context.Context, string) (ProbeResult, error) {
	return ProbeResult{}, fmt.Errorf("%w: container mode unsupported on this platform", model.ErrPerimeterFailed)
}

func probeHost(_ context.Context, materialRoot string, _ func(string) (string, error)) (ProbeResult, error) {
	return ProbeResult{MaterialRoot: materialRoot, SandboxOK: false, UID: os.Geteuid(), Mode: "unsupported"}, nil
}

func runSandbox(context.Context, RunRequest) (RunResult, error) {
	return RunResult{}, fmt.Errorf("%w: sandbox unsupported on this platform", model.ErrPerimeterFailed)
}
