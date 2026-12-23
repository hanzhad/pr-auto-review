package upgrade

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
)

const (
	ModeDockerRun         = "docker-run"
	ModeDockerCompose     = "docker-compose"
	ModeDockerRunFallback = "docker-run-fallback"
)

type ContainerMount struct {
	Type, Name, Source, Destination string
	RW                              bool
}
type ContainerInfo struct {
	ID, Name, Image string
	State           struct{ Running bool }
	Config          struct {
		Image, User string
		Env         []string
		Labels      map[string]string
	}
	HostConfig struct {
		Init, Privileged, ReadonlyRootfs bool
		CapDrop, CapAdd, SecurityOpt     []string
		NetworkMode                      string
		Tmpfs                            map[string]string
		RestartPolicy                    struct {
			Name              string
			MaximumRetryCount int
		}
	}
	Mounts          []ContainerMount
	NetworkSettings struct{ Networks map[string]struct{} }
}
type ComposeConfig struct {
	Project, Service, WorkingDir, EnvFile string
	ConfigFiles                           []string
}

func InspectContainer(ctx context.Context, runner DockerRunner, name string) (ContainerInfo, error) {
	out, err := runner.Run(ctx, DockerCmd{Args: []string{"inspect", "--type", "container", name}})
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return ContainerInfo{}, wrapErr(ErrDockerUnavailable, "docker CLI not found in PATH", err)
		}
		return ContainerInfo{}, wrapErr(ErrContainerNotFound, fmt.Sprintf("inspect container %q failed: %s", name, cmp.Or(scrubStderr(out.Stderr), err.Error())), err)
	}
	var infos []ContainerInfo
	if err := json.Unmarshal(out.Stdout, &infos); err != nil || len(infos) == 0 {
		return ContainerInfo{}, wrapErr(ErrContainerNotFound, fmt.Sprintf("container %q inspect failed", name), err)
	}
	return infos[0], nil
}

func ValidatePerimeter(info ContainerInfo) error {
	if info.HostConfig.Privileged {
		return wrapErr(ErrPerimeterViolation, "privileged container is not allowed", nil)
	}
	for _, m := range info.Mounts {
		if strings.Contains(strings.ToLower(m.Source), "docker.sock") || strings.Contains(strings.ToLower(m.Destination), "docker.sock") {
			return wrapErr(ErrPerimeterViolation, "docker.sock mount is not allowed", nil)
		}
	}
	return nil
}

func DetectMode(info ContainerInfo, fileExists func(string) bool, hasComposeCLI bool) (string, ComposeConfig) {
	l := info.Config.Labels
	proj, svc, wd := l["com.docker.compose.project"], l["com.docker.compose.service"], l["com.docker.compose.project.working_dir"]
	if proj == "" && svc == "" {
		return ModeDockerRun, ComposeConfig{}
	}
	resolve := func(p string) string {
		if p == "" || path.IsAbs(p) || wd == "" {
			return p
		}
		return path.Join(wd, p)
	}
	cfg := ComposeConfig{Project: proj, Service: svc, WorkingDir: wd, EnvFile: resolve(l["com.docker.compose.project.environment_file"])}
	for _, f := range strings.Split(l["com.docker.compose.project.config_files"], ",") {
		if f = strings.TrimSpace(f); f != "" {
			cfg.ConfigFiles = append(cfg.ConfigFiles, resolve(f))
		}
	}
	if !hasComposeCLI || svc == "" || len(cfg.ConfigFiles) == 0 || fileExists == nil || (cfg.EnvFile != "" && !fileExists(cfg.EnvFile)) || slices.ContainsFunc(cfg.ConfigFiles, func(f string) bool { return !fileExists(f) }) {
		return ModeDockerRunFallback, cfg
	}
	return ModeDockerCompose, cfg
}

func BuildCreateArgs(info ContainerInfo, targetImage string, oldImageEnv []string) ([]string, []string, []string, error) {
	if err := ValidatePerimeter(info); err != nil {
		return nil, nil, nil, err
	}
	args := []string{"create", "--name", strings.TrimPrefix(info.Name, "/")}
	if rp := info.HostConfig.RestartPolicy; rp.Name != "" && rp.Name != "no" {
		args = append(args, "--restart", map[bool]string{true: rp.Name + ":" + strconv.Itoa(rp.MaximumRetryCount), false: rp.Name}[rp.Name == "on-failure" && rp.MaximumRetryCount > 0])
	}
	if info.HostConfig.Init {
		args = append(args, "--init")
	}
	if info.Config.User != "" {
		args = append(args, "--user", info.Config.User)
	}
	if info.HostConfig.ReadonlyRootfs {
		args = append(args, "--read-only")
	}
	rep := func(f string, vs []string) {
		for _, v := range vs {
			args = append(args, f, v)
		}
	}
	rep("--cap-drop", info.HostConfig.CapDrop)
	rep("--cap-add", info.HostConfig.CapAdd)
	rep("--security-opt", info.HostConfig.SecurityOpt)
	netMode := info.HostConfig.NetworkMode
	if netMode != "" && netMode != "default" {
		args = append(args, "--network", netMode)
	}
	var extraNets []string
	if netMode != "host" && netMode != "none" && !strings.HasPrefix(netMode, "container:") {
		primary := map[bool]string{true: "bridge", false: netMode}[netMode == "" || netMode == "default"]
		for n := range info.NetworkSettings.Networks {
			if n != primary {
				extraNets = append(extraNets, n)
			}
		}
		slices.Sort(extraNets)
	}
	tmpfs := maps.Clone(info.HostConfig.Tmpfs)
	if tmpfs == nil {
		tmpfs = map[string]string{}
	}
	for _, m := range info.Mounts {
		if m.Type == "tmpfs" && m.Destination != "" {
			if _, ok := tmpfs[m.Destination]; !ok {
				tmpfs[m.Destination] = ""
			}
		}
	}
	for _, t := range slices.Sorted(maps.Keys(tmpfs)) {
		args = append(args, "--tmpfs", map[bool]string{true: t + ":" + tmpfs[t], false: t}[tmpfs[t] != ""])
	}
	for _, m := range info.Mounts {
		if m.Type == "volume" || m.Type == "bind" {
			ro := map[bool]string{true: "", false: ",readonly"}[m.RW]
			src := map[bool]string{true: m.Source, false: m.Name}[m.Type == "bind"]
			args = append(args, "--mount", fmt.Sprintf("type=%s,source=%s,target=%s%s", m.Type, src, m.Destination, ro))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(info.Config.Labels)) {
		if !strings.HasPrefix(k, "com.docker.compose.") {
			args = append(args, "--label", k+"="+info.Config.Labels[k])
		}
	}
	oldEnv := map[string]string{}
	for _, kv := range oldImageEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			oldEnv[k] = v
		}
	}
	var cmdEnv []string
	for _, kv := range info.Config.Env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.HasPrefix(k, "DOCKER_") || (oldEnv[k] == v && v != "") {
			continue
		}
		if k == "PATH" || k == "HOME" || k == "TMPDIR" || strings.HasPrefix(k, "XDG_") {
			args = append(args, "-e", kv)
			continue
		}
		args, cmdEnv = append(args, "-e", k), append(cmdEnv, kv)
	}
	return append(args, targetImage), cmdEnv, extraNets, nil
}
