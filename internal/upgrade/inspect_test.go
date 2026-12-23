package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type scriptedDockerRunner struct {
	calls []DockerCmd
	fn    func(idx int, cmd DockerCmd) (DockerOutput, error)
}

func (r *scriptedDockerRunner) Run(_ context.Context, cmd DockerCmd) (DockerOutput, error) {
	idx := len(r.calls)
	r.calls = append(r.calls, cmd)
	if r.fn != nil {
		return r.fn(idx, cmd)
	}
	return DockerOutput{}, nil
}

func composeEquivalentContainerJSON(name string) []byte {
	homeReviewer := filepath.Join("/home", "reviewer")
	homeRV := filepath.Join("/home", "rv")
	payload := []map[string]any{
		{
			"Id":    "abc123def456",
			"Name":  "/" + name,
			"Image": "sha256:oldimageid",
			"State": map[string]any{"Running": true},
			"Config": map[string]any{
				"Image": "ghcr.io/hanzhad/pr-auto-review:2.3.0",
				"User":  "0",
				"Env": []string{
					"VAR_LIB_DIR=/var/lib/auto-review",
					"PATH=/usr/local/bin:/usr/bin",
					"HOME=/custom/home",
					"TMPDIR=/custom/tmp",
					"XDG_CACHE_HOME=/custom/xdg",
					"DOCKER_HOST=unix:///should/not/inject",
					"AUTO_REVIEW_CONFIG=/var/lib/auto-review/config.yaml",
					"CUSTOM_API_KEY=synthetic-test-secret-value-42",
				},
				"Labels": map[string]string{
					"com.docker.compose.project":      "pr-auto-review",
					"com.docker.compose.service":      "auto-review",
					"org.opencontainers.image.source": "https://github.com/hanzhad/pr-auto-review",
				},
			},
			"HostConfig": map[string]any{
				"Init":           true,
				"Privileged":     false,
				"ReadonlyRootfs": true,
				"CapDrop":        []string{"ALL"},
				"CapAdd":         []string{"SETUID", "SETGID"},
				"SecurityOpt":    []string{"no-new-privileges:true"},
				"NetworkMode":    "app-net",
				"RestartPolicy":  map[string]any{"Name": "unless-stopped", "MaximumRetryCount": 5},
				"Tmpfs": map[string]string{
					"/run/auto-review": "size=32M,mode=0700,uid=10001,gid=10001",
					"/tmp":             "",
					homeReviewer:       "size=512M,mode=0700,uid=10001,gid=10001",
				},
			},
			"Mounts": []map[string]any{
				{"Type": "tmpfs", "Destination": homeReviewer, "RW": true},
				{"Type": "tmpfs", "Destination": homeRV, "RW": true},
				{"Type": "volume", "Name": "auto-review-state", "Source": "/var/lib/docker/volumes/auto-review-state/_data", "Destination": "/var/lib/auto-review", "RW": true},
				{"Type": "volume", "Name": "auto-review-clones", "Source": "/var/lib/docker/volumes/auto-review-clones/_data", "Destination": "/var/lib/auto-review/clones", "RW": true},
				{"Type": "volume", "Name": "auto-review-material", "Source": "/var/lib/docker/volumes/auto-review-material/_data", "Destination": "/var/cache/auto-review-material", "RW": false},
			},
			"NetworkSettings": map[string]any{
				"Networks": map[string]any{
					"app-net":   map[string]any{},
					"extra-net": map[string]any{},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func TestInspectAndBuildCreateArgsParity(t *testing.T) {
	homeReviewer := filepath.Join("/home", "reviewer")
	homeRV := filepath.Join("/home", "rv")
	runner := &scriptedDockerRunner{
		fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
			if slices.Equal(cmd.Args, []string{"inspect", "--type", "container", "auto-review"}) {
				return DockerOutput{Stdout: composeEquivalentContainerJSON("auto-review")}, nil
			}
			t.Fatalf("unexpected docker command: %v", cmd.Args)
			return DockerOutput{}, nil
		},
	}

	info, err := InspectContainer(context.Background(), runner, "auto-review")
	if err != nil {
		t.Fatalf("InspectContainer failed: %v", err)
	}
	if err := ValidatePerimeter(info); err != nil {
		t.Fatalf("ValidatePerimeter unexpected error: %v", err)
	}

	oldImageEnv := []string{
		"VAR_LIB_DIR=/var/lib/auto-review",
		"PATH=/usr/local/bin:/usr/bin",
		"HOME=/root",
	}
	args, env, extraNets, err := BuildCreateArgs(info, "ghcr.io/hanzhad/pr-auto-review:2.4.0", oldImageEnv)
	if err != nil {
		t.Fatalf("BuildCreateArgs failed: %v", err)
	}

	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--name auto-review",
		"--restart unless-stopped",
		"--init",
		"--user 0",
		"--read-only",
		"--cap-drop ALL",
		"--cap-add SETUID",
		"--cap-add SETGID",
		"--security-opt no-new-privileges:true",
		"--network app-net",
		"--tmpfs /run/auto-review:size=32M,mode=0700,uid=10001,gid=10001",
		"--tmpfs /tmp",
		"--tmpfs " + homeReviewer + ":size=512M,mode=0700,uid=10001,gid=10001",
		"--tmpfs " + homeRV,
		"--mount type=volume,source=auto-review-state,target=/var/lib/auto-review",
		"--mount type=volume,source=auto-review-clones,target=/var/lib/auto-review/clones",
		"--mount type=volume,source=auto-review-material,target=/var/cache/auto-review-material,readonly",
		"--label org.opencontainers.image.source=https://github.com/hanzhad/pr-auto-review",
		"-e HOME=/custom/home",
		"-e TMPDIR=/custom/tmp",
		"-e XDG_CACHE_HOME=/custom/xdg",
		"-e AUTO_REVIEW_CONFIG",
		"-e CUSTOM_API_KEY",
		"ghcr.io/hanzhad/pr-auto-review:2.4.0",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("create args missing %q\ngot: %s", want, joined)
		}
	}

	// Ensure no trailing colon on empty tmpfs options and no duplicate targets.
	if strings.Contains(joined, "--tmpfs /tmp:") || strings.Contains(joined, "--tmpfs "+homeRV+":") {
		t.Fatalf("empty tmpfs option must not emit trailing colon: %s", joined)
	}
	if strings.Count(joined, "--tmpfs "+homeReviewer) != 1 {
		t.Fatalf("tmpfs target %s duplicated: %s", homeReviewer, joined)
	}
	// Ensure compose labels and image-baked vars are omitted.
	if strings.Contains(joined, "com.docker.compose.") {
		t.Fatalf("compose labels must be stripped from docker create args: %s", joined)
	}
	if strings.Contains(joined, "VAR_LIB_DIR") || strings.Contains(joined, "-e PATH") {
		t.Fatalf("unchanged image-baked vars must be omitted: %s", joined)
	}
	// Ensure secret value never appears in argv, only in DockerCmd.Env.
	if strings.Contains(joined, "synthetic-test-secret-value-42") {
		t.Fatalf("secret value leaked into docker create argv: %s", joined)
	}
	if strings.Contains(joined, "unless-stopped:5") {
		t.Fatalf("restart MaxRetry must not be appended for unless-stopped: %s", joined)
	}
	if !slices.Contains(env, "CUSTOM_API_KEY=synthetic-test-secret-value-42") {
		t.Fatalf("secret env missing from DockerCmd.Env: %v", env)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "DOCKER_") {
			t.Fatalf("DOCKER_* var must not be injected into DockerCmd.Env: %q", kv)
		}
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "TMPDIR=") || strings.HasPrefix(kv, "XDG_CACHE_HOME=") {
			t.Fatalf("overridden process var must use -e KEY=VAL, not DockerCmd.Env: %q", kv)
		}
	}
	if !slices.Equal(extraNets, []string{"extra-net"}) {
		t.Fatalf("extraNetworks = %v, want [extra-net]", extraNets)
	}
}

func TestBuildCreateArgsRestartAndSpecialNetworkModes(t *testing.T) {
	base := ContainerInfo{
		Name: "/auto-review",
	}
	base.Config.Image = "ghcr.io/hanzhad/pr-auto-review:2.3.0"
	base.HostConfig.RestartPolicy.Name = "on-failure"
	base.HostConfig.RestartPolicy.MaximumRetryCount = 3
	base.HostConfig.NetworkMode = "default"
	base.NetworkSettings.Networks = map[string]struct{}{"bridge": {}, "sec-net": {}}

	args, _, extra, err := BuildCreateArgs(base, "ghcr.io/hanzhad/pr-auto-review:2.4.0", nil)
	if err != nil {
		t.Fatalf("BuildCreateArgs failed: %v", err)
	}
	if !strings.Contains(strings.Join(args, " "), "--restart on-failure:3") {
		t.Fatalf("expected --restart on-failure:3 in %v", args)
	}
	if !slices.Equal(extra, []string{"sec-net"}) {
		t.Fatalf("extra = %v, want [sec-net]", extra)
	}

	for _, policy := range []string{"", "no"} {
		c := base
		c.HostConfig.RestartPolicy.Name = policy
		c.HostConfig.RestartPolicy.MaximumRetryCount = 2
		got, _, _, err := BuildCreateArgs(c, "ghcr.io/hanzhad/pr-auto-review:2.4.0", nil)
		if err != nil {
			t.Fatalf("BuildCreateArgs(%q) failed: %v", policy, err)
		}
		if slices.Contains(got, "--restart") {
			t.Fatalf("restart policy %q must omit --restart flag: %v", policy, got)
		}
	}

	for _, mode := range []string{"host", "none", "container:sidecar"} {
		c := base
		c.HostConfig.NetworkMode = mode
		_, _, extraNets, err := BuildCreateArgs(c, "ghcr.io/hanzhad/pr-auto-review:2.4.0", nil)
		if err != nil {
			t.Fatalf("BuildCreateArgs(net=%q) failed: %v", mode, err)
		}
		if len(extraNets) != 0 {
			t.Fatalf("network mode %q must skip network connect, got %v", mode, extraNets)
		}
	}
}

func TestValidatePerimeterRejectsUnsafeContainer(t *testing.T) {
	t.Run("privileged", func(t *testing.T) {
		var info ContainerInfo
		info.HostConfig.Privileged = true
		if err := ValidatePerimeter(info); !errors.Is(err, ErrPerimeterViolation) {
			t.Fatalf("err = %v, want ErrPerimeterViolation", err)
		}
	})

	t.Run("docker sock source", func(t *testing.T) {
		var info ContainerInfo
		info.Mounts = []ContainerMount{{Type: "bind", Source: "/var/run/docker.sock", Destination: "/tmp/sock"}}
		if err := ValidatePerimeter(info); !errors.Is(err, ErrPerimeterViolation) {
			t.Fatalf("err = %v, want ErrPerimeterViolation", err)
		}
	})

	t.Run("docker sock destination", func(t *testing.T) {
		var info ContainerInfo
		info.Mounts = []ContainerMount{{Type: "bind", Source: "/tmp/x", Destination: "/var/run/docker.sock"}}
		if err := ValidatePerimeter(info); !errors.Is(err, ErrPerimeterViolation) {
			t.Fatalf("err = %v, want ErrPerimeterViolation", err)
		}
	})
}

func TestDetectMode(t *testing.T) {
	t.Run("docker-run without compose labels", func(t *testing.T) {
		var info ContainerInfo
		mode, _ := DetectMode(info, func(string) bool { return true }, true)
		if mode != ModeDockerRun {
			t.Fatalf("mode = %q, want %q", mode, ModeDockerRun)
		}
	})

	t.Run("docker-compose with resolved files and env file", func(t *testing.T) {
		var info ContainerInfo
		info.Config.Labels = map[string]string{
			"com.docker.compose.project":                  "pr-auto-review",
			"com.docker.compose.service":                  "auto-review",
			"com.docker.compose.project.working_dir":      "/srv/auto-review",
			"com.docker.compose.project.config_files":     "docker-compose.yml,/srv/auto-review/override.yml",
			"com.docker.compose.project.environment_file": "/srv/auto-review/.env",
		}
		existing := map[string]bool{
			"/srv/auto-review/docker-compose.yml": true,
			"/srv/auto-review/override.yml":       true,
			"/srv/auto-review/.env":               true,
		}
		mode, cfg := DetectMode(info, func(p string) bool { return existing[p] }, true)
		if mode != ModeDockerCompose {
			t.Fatalf("mode = %q, want %q", mode, ModeDockerCompose)
		}
		if cfg.WorkingDir != "/srv/auto-review" || cfg.EnvFile != "/srv/auto-review/.env" {
			t.Fatalf("unexpected compose cfg: %+v", cfg)
		}
		wantFiles := []string{"/srv/auto-review/docker-compose.yml", "/srv/auto-review/override.yml"}
		if !slices.Equal(cfg.ConfigFiles, wantFiles) {
			t.Fatalf("ConfigFiles = %v, want %v", cfg.ConfigFiles, wantFiles)
		}
	})

	t.Run("docker-run-fallback when compose file missing or unavailable", func(t *testing.T) {
		var info ContainerInfo
		info.Config.Labels = map[string]string{
			"com.docker.compose.project":              "pr-auto-review",
			"com.docker.compose.service":              "auto-review",
			"com.docker.compose.project.working_dir":  "/srv/auto-review",
			"com.docker.compose.project.config_files": "docker-compose.yml",
		}
		if mode, _ := DetectMode(info, func(string) bool { return false }, true); mode != ModeDockerRunFallback {
			t.Fatalf("missing file mode = %q, want %q", mode, ModeDockerRunFallback)
		}
		if mode, _ := DetectMode(info, func(string) bool { return true }, false); mode != ModeDockerRunFallback {
			t.Fatalf("no compose CLI mode = %q, want %q", mode, ModeDockerRunFallback)
		}
	})
}

func TestExecDockerRunnerMergesEnvWithoutDroppingHostVars(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "docker")
	body := "#!/bin/sh\nprintf 'PATH=%s\\nDOCKER_HOST=%s\\nCUSTOM_KEY=%s\\n' \"$PATH\" \"$DOCKER_HOST\" \"$CUSTOM_KEY\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///var/run/test.sock")

	var runner ExecDockerRunner
	out, err := runner.Run(context.Background(), DockerCmd{
		Args: []string{"version"},
		Env:  []string{"CUSTOM_KEY=synthetic-val"},
	})
	if err != nil {
		t.Fatalf("ExecDockerRunner.Run failed: %v", err)
	}
	got := string(out.Stdout)
	if !strings.Contains(got, "PATH="+dir) {
		t.Fatalf("host PATH dropped: %q", got)
	}
	if !strings.Contains(got, "DOCKER_HOST=unix:///var/run/test.sock") {
		t.Fatalf("DOCKER_HOST dropped: %q", got)
	}
	if !strings.Contains(got, "CUSTOM_KEY=synthetic-val") {
		t.Fatalf("cmd.Env entry missing: %q", got)
	}
}
