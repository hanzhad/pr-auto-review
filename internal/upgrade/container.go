package upgrade

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const defaultImageRepo = "ghcr.io/hanzhad/pr-auto-review"

type ContainerUpgradeOptions struct {
	ContainerName, ImageRepo                                         string
	Target                                                           ReleaseInfo
	ExplicitVersion, Force                                           bool
	DrainTimeout, DrainPollInterval, ProbeTimeout, ProbePollInterval time.Duration
	StopTimeoutSec                                                   int
}
type ContainerUpgradeResult struct {
	Status          string   `json:"status"`
	Container       string   `json:"container"`
	Mode            string   `json:"mode"`
	PreviousVersion string   `json:"previous_version,omitempty"`
	TargetVersion   string   `json:"target_version"`
	PreviousImage   string   `json:"previous_image,omitempty"`
	TargetImage     string   `json:"target_image"`
	DrainWaitedMS   int64    `json:"drain_waited_ms,omitempty"`
	DrainSkipped    bool     `json:"drain_skipped,omitempty"`
	ProbeOK         bool     `json:"probe_ok,omitempty"`
	RolledBack      bool     `json:"rolled_back,omitempty"`
	RollbackReason  string   `json:"rollback_reason,omitempty"`
	SecretsMode      string   `json:"secrets_mode,omitempty"`
	SecretsPreserved bool     `json:"secrets_preserved,omitempty"`
	MissingSecrets   []string `json:"missing_secrets,omitempty"`
	PrunedImages     []string `json:"pruned_images,omitempty"`
	Warnings         []string `json:"warnings,omitempty"`
	Error           string   `json:"error,omitempty"`
}
type ContainerUpgrader struct {
	Runner     DockerRunner
	FileExists func(string) bool
}

func (u *ContainerUpgrader) Plan(ctx context.Context, opts ContainerUpgradeOptions) (ContainerUpgradeResult, error) {
	res, _, _, _, err := u.prepare(ctx, opts)
	if err == nil && res.Status != "up_to_date" {
		res.Status = "checked"
	}
	return res, err
}

func (u *ContainerUpgrader) Execute(ctx context.Context, opts ContainerUpgradeOptions) (ContainerUpgradeResult, error) {
	res, info, cfg, runner, err := u.prepare(ctx, opts)
	if err != nil || res.Status == "up_to_date" {
		return res, err
	}
	if out, perr := runner.Run(ctx, DockerCmd{Args: []string{"pull", res.TargetImage}}); perr != nil {
		werr := wrapErr(ErrImagePullFailed, fmt.Sprintf("pull %s failed: %s", res.TargetImage, scrubStderr(out.Stderr)), perr)
		res.Status, res.Error = "failed", werr.Error()
		return res, werr
	}
	dr, derr := DrainContainer(ctx, runner, DrainOptions{ContainerName: opts.ContainerName, WasRunning: info.State.Running, Force: opts.Force, Timeout: opts.DrainTimeout, PollInterval: opts.DrainPollInterval})
	res.DrainWaitedMS, res.DrainSkipped = dr.Waited.Milliseconds(), dr.Skipped
	if derr != nil {
		res.Status, res.Error = "failed", derr.Error()
		return res, derr
	}
	releaseHold := func() {}
	var held bool
	if volName := runtimeVolumeName(info); volName != "" {
		var warn string
		releaseHold, held, warn = startRuntimeHold(ctx, runner, opts.ContainerName, volName, res.TargetImage)
		defer releaseHold()
		if warn != "" {
			res.Warnings = append(res.Warnings, warn)
		}
	}
	var newInfo ContainerInfo
	backupName := opts.ContainerName + "-prev"
	stopped, renamed, cutErr := cutoverContainer(ctx, runner, res.Mode, opts.ContainerName, backupName, info, cfg, res.TargetImage, cmp.Or(opts.StopTimeoutSec, 30))
	if cutErr == nil {
		if ni, ierr := InspectContainer(ctx, runner, opts.ContainerName); ierr != nil {
			cutErr = wrapErr(ErrCutoverFailed, "post-cutover inspect failed", ierr)
		} else {
			newInfo = ni
			cutErr = ValidatePerimeter(ni)
		}
	}
	if cutErr == nil && info.State.Running {
		if cutErr = waitForProbe(ctx, runner, opts.ContainerName, opts.ProbeTimeout, opts.ProbePollInterval); cutErr == nil {
			res.ProbeOK = true
		}
	}
	if cutErr != nil {
		releaseHold()
		return rollbackContainer(ctx, runner, res, info, cfg, backupName, stopped, renamed, cutErr)
	}
	if res.Mode != ModeDockerCompose {
		if _, e := runner.Run(ctx, DockerCmd{Args: []string{"rm", backupName}}); e != nil {
			res.Warnings = append(res.Warnings, "backup container cleanup failed")
		}
	}
	releaseHold()
	if held {
		res.SecretsPreserved = true
	}
	pruned, pruneWarns := PruneSupersededImages(ctx, runner, cmp.Or(opts.ImageRepo, defaultImageRepo), newInfo.Image)
	res.PrunedImages = pruned
	res.Warnings = append(res.Warnings, pruneWarns...)
	if info.State.Running {
		populateHealth(ctx, runner, opts.ContainerName, &res)
	}
	res.Status = "upgraded"
	return res, nil
}

func (u *ContainerUpgrader) prepare(ctx context.Context, opts ContainerUpgradeOptions) (ContainerUpgradeResult, ContainerInfo, ComposeConfig, DockerRunner, error) {
	runner := cmp.Or[DockerRunner](u.Runner, ExecDockerRunner{})
	imgTag := cmp.Or(strings.TrimPrefix(opts.Target.ImageTag, "v"), opts.Target.Version.Canonical())
	res := ContainerUpgradeResult{Container: opts.ContainerName, TargetVersion: cmp.Or(opts.Target.Tag, opts.Target.Version.Tag()), TargetImage: cmp.Or(opts.ImageRepo, defaultImageRepo) + ":" + imgTag}
	info, err := InspectContainer(ctx, runner, opts.ContainerName)
	if err != nil {
		res.Status, res.Error = "failed", err.Error()
		return res, info, ComposeConfig{}, runner, err
	}
	res.PreviousImage = info.Config.Image
	if err := ValidatePerimeter(info); err != nil {
		res.Status, res.Error = "failed", err.Error()
		return res, info, ComposeConfig{}, runner, err
	}
	exists := u.FileExists
	if exists == nil {
		exists = func(p string) bool { _, e := os.Stat(p); return e == nil }
	}
	hasCompose := (info.Config.Labels["com.docker.compose.project"] != "" || info.Config.Labels["com.docker.compose.service"] != "") && func() bool { _, e := runner.Run(ctx, DockerCmd{Args: []string{"compose", "version"}}); return e == nil }()
	mode, cfg := DetectMode(info, exists, hasCompose)
	res.Mode = mode
	var vEnv struct{ Version string }
	if info.State.Running {
		if out, e := runner.Run(ctx, DockerCmd{Args: []string{"exec", opts.ContainerName, "auto-review", "version", "--json"}}); e == nil && json.Unmarshal(out.Stdout, &vEnv) == nil {
			res.PreviousVersion = vEnv.Version
		}
	}
	if res.PreviousVersion == "" {
		if i := strings.LastIndex(info.Config.Image, ":"); i >= 0 && i < len(info.Config.Image)-1 {
			res.PreviousVersion = info.Config.Image[i+1:]
		}
	}
	if EvaluateVersion(res.PreviousVersion, opts.Target.Version, opts.Force, opts.ExplicitVersion).Action == ActionUpToDate {
		res.Status = "up_to_date"
	}
	return res, info, cfg, runner, nil
}

func cutoverContainer(ctx context.Context, runner DockerRunner, mode, name, backupName string, info ContainerInfo, cfg ComposeConfig, targetImage string, stopSec int) (stopped, renamed bool, err error) {
	if mode == ModeDockerCompose {
		return false, false, runComposeUp(ctx, runner, cfg, targetImage)
	}
	var oldEnv []string
	if info.Image != "" {
		var imgs []struct{ Config struct{ Env []string } }
		if out, e := runner.Run(ctx, DockerCmd{Args: []string{"image", "inspect", info.Image}}); e == nil && json.Unmarshal(out.Stdout, &imgs) == nil && len(imgs) > 0 {
			oldEnv = imgs[0].Config.Env
		}
	}
	createArgs, cmdEnv, extraNets, err := BuildCreateArgs(info, targetImage, oldEnv)
	if err != nil {
		return false, false, err
	}
	cmds := []DockerCmd{{Args: []string{"rename", name, backupName}}, {Args: createArgs, Env: cmdEnv}}
	if info.State.Running {
		cmds = append([]DockerCmd{{Args: []string{"stop", "-t", fmt.Sprint(stopSec), name}}}, cmds...)
	}
	for _, n := range extraNets {
		cmds = append(cmds, DockerCmd{Args: []string{"network", "connect", n, name}})
	}
	if info.State.Running {
		cmds = append(cmds, DockerCmd{Args: []string{"start", name}})
	}
	for _, c := range cmds {
		if out, e := runner.Run(ctx, c); e != nil {
			return stopped, renamed, wrapErr(ErrCutoverFailed, c.Args[0]+" failed: "+scrubStderr(out.Stderr), e)
		}
		stopped, renamed = stopped || c.Args[0] == "stop", renamed || c.Args[0] == "rename"
	}
	return stopped, renamed, nil
}

func runComposeUp(ctx context.Context, runner DockerRunner, cfg ComposeConfig, image string) error {
	rawYAML, err := yaml.Marshal(map[string]map[string]map[string]string{"services": {cfg.Service: {"image": image}}})
	if err != nil {
		return wrapErr(ErrCutoverFailed, "marshal compose override failed", err)
	}
	args := []string{"compose"}
	if cfg.WorkingDir != "" {
		args = append(args, "--project-directory", cfg.WorkingDir)
	}
	for _, f := range cfg.ConfigFiles {
		args = append(args, "-f", f)
	}
	if cfg.EnvFile != "" {
		args = append(args, "--env-file", cfg.EnvFile)
	}
	args = append(args, "-f", "-", "up", "-d", "--no-build", "--pull", "never", "--force-recreate", "--no-deps", cfg.Service)
	if out, rerr := runner.Run(ctx, DockerCmd{Args: args, Stdin: bytes.NewReader(rawYAML)}); rerr != nil {
		return wrapErr(ErrCutoverFailed, "compose up failed: "+scrubStderr(out.Stderr), rerr)
	}
	return nil
}

func waitForProbe(ctx context.Context, runner DockerRunner, name string, timeout, interval time.Duration) error {
	deadline, interval := time.Now().Add(cmp.Or(timeout, 30*time.Second)), cmp.Or(interval, time.Second)
	for {
		if out, err := runner.Run(ctx, DockerCmd{Args: []string{"inspect", "--format", "{{.State.Running}}", name}}); err == nil && strings.TrimSpace(string(out.Stdout)) == "false" {
			return wrapErr(ErrProbeFailed, "container exited during startup", nil)
		}
		probeOut, perr := runner.Run(ctx, DockerCmd{Args: []string{"exec", name, "auto-review", "probe", "--json"}})
		var env struct {
			OK        bool `json:"ok"`
			SandboxOK bool `json:"sandbox_ok"`
			Prompts   int  `json:"prompts"`
		}
		if perr == nil && json.Unmarshal(probeOut.Stdout, &env) == nil && env.OK && env.SandboxOK && env.Prompts == 0 {
			return nil
		}
		if !time.Now().Before(deadline) {
			return wrapErr(ErrProbeFailed, "readiness probe timed out", perr)
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return wrapErr(ErrProbeFailed, "readiness probe canceled", ctx.Err())
		case <-t.C:
		}
	}
}

func rollbackContainer(ctx context.Context, runner DockerRunner, res ContainerUpgradeResult, info ContainerInfo, cfg ComposeConfig, backupName string, stopped, renamed bool, cause error) (ContainerUpgradeResult, error) {
	var rbErr error
	switch {
	case res.Mode == ModeDockerCompose:
		rbErr = runComposeUp(ctx, runner, cfg, cmp.Or(info.Config.Image, info.Image))
	case renamed:
		_, _ = runner.Run(ctx, DockerCmd{Args: []string{"rm", "-f", res.Container}})
		if out, e := runner.Run(ctx, DockerCmd{Args: []string{"rename", backupName, res.Container}}); e != nil {
			rbErr = fmt.Errorf("restore backup failed: %s: %w", scrubStderr(out.Stderr), e)
		}
	}
	if rbErr == nil && (renamed || stopped) && info.State.Running {
		if out, se := runner.Run(ctx, DockerCmd{Args: []string{"start", res.Container}}); se != nil {
			rbErr = fmt.Errorf("restart failed: %s: %w", scrubStderr(out.Stderr), se)
		}
	}
	if rbErr != nil {
		combined := wrapErr(ErrRollbackFailed, "rollback failed after cutover error", errors.Join(cause, rbErr))
		res.Status, res.Error = "failed", combined.Error()
		return res, combined
	}
	res.Status, res.RolledBack, res.RollbackReason, res.Error = "rolled_back", true, cause.Error(), cause.Error()
	if info.State.Running {
		populateHealth(ctx, runner, res.Container, &res)
	}
	return res, cause
}

func populateHealth(ctx context.Context, runner DockerRunner, name string, res *ContainerUpgradeResult) {
	out, err := runner.Run(ctx, DockerCmd{Args: []string{"exec", name, "auto-review", "health", "--json"}})
	var env struct {
		Mode    string
		Secrets []struct{ Name, Readiness string }
	}
	if err != nil || json.Unmarshal(out.Stdout, &env) != nil {
		return
	}
	res.SecretsMode = env.Mode
	for _, s := range env.Secrets {
		if s.Readiness == "missing" {
			res.MissingSecrets = append(res.MissingSecrets, s.Name)
		}
	}
	slices.Sort(res.MissingSecrets)
}
