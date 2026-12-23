package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func testRelease(tag string) ReleaseInfo {
	v, _ := ParseStrictVersion(tag)
	return ReleaseInfo{
		Tag:      v.Tag(),
		Version:  v,
		ImageTag: v.Canonical(),
	}
}

func testOpts(targetTag string) ContainerUpgradeOptions {
	return ContainerUpgradeOptions{
		ContainerName:     "auto-review",
		Target:            testRelease(targetTag),
		ImageRepo:         "ghcr.io/hanzhad/pr-auto-review",
		DrainTimeout:      50 * time.Millisecond,
		DrainPollInterval: time.Millisecond,
		ProbeTimeout:      50 * time.Millisecond,
		ProbePollInterval: time.Millisecond,
		StopTimeoutSec:    10,
	}
}

func inspectWithComposeJSON(running bool, privileged bool) []byte {
	payload := []map[string]any{
		{
			"Id":    "oldcontainerid",
			"Name":  "/auto-review",
			"Image": "sha256:oldimg",
			"State": map[string]any{"Running": running},
			"Config": map[string]any{
				"Image": "ghcr.io/hanzhad/pr-auto-review:2.3.0",
				"User":  "0",
				"Labels": map[string]string{
					"com.docker.compose.project":                  "pr-auto-review",
					"com.docker.compose.service":                  "auto-review",
					"com.docker.compose.project.working_dir":      "/srv/auto-review",
					"com.docker.compose.project.config_files":     "docker-compose.yml",
					"com.docker.compose.project.environment_file": "/srv/auto-review/.env",
				},
			},
			"HostConfig": map[string]any{
				"Init":           true,
				"Privileged":     privileged,
				"ReadonlyRootfs": true,
				"CapDrop":        []string{"ALL"},
				"CapAdd":         []string{"SETUID", "SETGID"},
				"SecurityOpt":    []string{"no-new-privileges:true"},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func TestContainerUpgraderPlanAndIdempotency(t *testing.T) {
	t.Run("plan performs zero mutations", func(t *testing.T) {
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					return DockerOutput{Stdout: composeEquivalentContainerJSON("auto-review")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
				case cmd.Args[0] == "pull" || cmd.Args[0] == "stop" || cmd.Args[0] == "rename" || cmd.Args[0] == "create" || cmd.Args[0] == "start" || cmd.Args[0] == "rm":
					t.Fatalf("Plan must not mutate container: %v", cmd.Args)
				}
				return DockerOutput{}, nil
			},
		}
		u := &ContainerUpgrader{Runner: runner}
		res, err := u.Plan(context.Background(), testOpts("v2.4.0"))
		if err != nil {
			t.Fatalf("Plan failed: %v", err)
		}
		if res.Status != "checked" {
			t.Fatalf("Status = %q, want checked", res.Status)
		}
		if res.TargetVersion != "v2.4.0" || res.TargetImage != "ghcr.io/hanzhad/pr-auto-review:2.4.0" {
			t.Fatalf("unexpected target fields: %+v", res)
		}
	})

	t.Run("up_to_date skips pull and cutover", func(t *testing.T) {
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					return DockerOutput{Stdout: composeEquivalentContainerJSON("auto-review")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.4.0"}`)}, nil
				case cmd.Args[0] == "pull" || cmd.Args[0] == "stop" || cmd.Args[0] == "rename" || cmd.Args[0] == "create" || cmd.Args[0] == "start":
					t.Fatalf("up_to_date must not mutate container: %v", cmd.Args)
				}
				return DockerOutput{}, nil
			},
		}
		u := &ContainerUpgrader{Runner: runner}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if res.Status != "up_to_date" {
			t.Fatalf("Status = %q, want up_to_date", res.Status)
		}
	})
}

func TestContainerUpgraderPullFailureLeavesContainerUntouched(t *testing.T) {
	runner := &scriptedDockerRunner{
		fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
			switch {
			case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
				return DockerOutput{Stdout: composeEquivalentContainerJSON("auto-review")}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
			case cmd.Args[0] == "pull":
				if cmd.Args[1] != "ghcr.io/hanzhad/pr-auto-review:2.4.0" {
					t.Fatalf("pull image = %q, want tag without leading v", cmd.Args[1])
				}
				return DockerOutput{Stderr: []byte("manifest unknown"), ExitCode: 1}, errors.New("exit 1")
			case cmd.Args[0] == "stop" || cmd.Args[0] == "rename" || cmd.Args[0] == "create" || cmd.Args[0] == "start":
				t.Fatalf("pull failure must leave running container untouched: %v", cmd.Args)
			}
			return DockerOutput{}, nil
		},
	}

	u := &ContainerUpgrader{Runner: runner}
	_, err := u.Execute(context.Background(), testOpts("v2.4.0"))
	if !errors.Is(err, ErrImagePullFailed) {
		t.Fatalf("err = %v, want ErrImagePullFailed", err)
	}
}

func TestContainerUpgraderDockerRunHappyPath(t *testing.T) {
	var order []string
	probeCount := 0
	runner := &scriptedDockerRunner{
		fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
			switch {
			case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
				return DockerOutput{Stdout: composeEquivalentContainerJSON("auto-review")}, nil
			case cmd.Args[0] == "image" && cmd.Args[1] == "inspect":
				return DockerOutput{Stdout: []byte(`[{"Config":{"Env":["VAR_LIB_DIR=/var/lib/auto-review"]}}]`)}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
			case cmd.Args[0] == "pull":
				order = append(order, "pull")
				if cmd.Args[1] != "ghcr.io/hanzhad/pr-auto-review:2.4.0" {
					t.Fatalf("unexpected pull image: %q", cmd.Args[1])
				}
				return DockerOutput{}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
			case cmd.Args[0] == "stop":
				order = append(order, "stop")
				return DockerOutput{}, nil
			case cmd.Args[0] == "rename":
				order = append(order, "rename")
				return DockerOutput{}, nil
			case cmd.Args[0] == "create":
				order = append(order, "create")
				return DockerOutput{Stdout: []byte("newid")}, nil
			case cmd.Args[0] == "network" && cmd.Args[1] == "connect":
				return DockerOutput{}, nil
			case cmd.Args[0] == "start":
				order = append(order, "start")
				return DockerOutput{}, nil
			case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
				return DockerOutput{Stdout: []byte("true\n")}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "probe"):
				probeCount++
				order = append(order, "probe")
				if probeCount == 1 {
					// Standalone fallback during daemon startup must be retried.
					return DockerOutput{Stdout: []byte(`{"ok":true,"sandbox_ok":true,"prompts":6}`)}, nil
				}
				return DockerOutput{Stdout: []byte(`{"ok":true,"sandbox_ok":true,"prompts":0}`)}, nil
			case cmd.Args[0] == "rm":
				order = append(order, "rm")
				return DockerOutput{}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "health"):
				order = append(order, "health")
				return DockerOutput{Stdout: []byte(`{"ok":true,"mode":"ram","secrets":[{"name":"Z_TOKEN","source":"ram","readiness":"missing"},{"name":"A_KEY","source":"ram","readiness":"missing"},{"name":"OK_KEY","source":"ram","readiness":"present"}]}`)}, nil
			}
			return DockerOutput{}, nil
		},
	}

	u := &ContainerUpgrader{
		Runner:     runner,
		FileExists: func(string) bool { return false }, // force docker-run-fallback
	}
	res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.Status != "upgraded" || !res.ProbeOK || res.RolledBack {
		t.Fatalf("unexpected result: %+v", res)
	}
	if probeCount != 2 {
		t.Fatalf("probeCount = %d, want 2 (retry on prompts > 0)", probeCount)
	}
	wantOrder := []string{"pull", "stop", "rename", "create", "start", "probe", "probe", "rm", "health"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("cutover order = %v, want %v", order, wantOrder)
	}
	if res.SecretsMode != "ram" || !slices.Equal(res.MissingSecrets, []string{"A_KEY", "Z_TOKEN"}) {
		t.Fatalf("secrets report = (%q, %v), want (ram, [A_KEY Z_TOKEN])", res.SecretsMode, res.MissingSecrets)
	}
}

func TestContainerUpgraderDockerComposeHappyPath(t *testing.T) {
	var seenComposeArgs []string
	var seenYAML string
	inspectCount := 0
	runner := &scriptedDockerRunner{
		fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
			switch {
			case cmd.Args[0] == "compose" && len(cmd.Args) == 2 && cmd.Args[1] == "version":
				return DockerOutput{Stdout: []byte("Docker Compose version v2.29.0")}, nil
			case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
				inspectCount++
				return DockerOutput{Stdout: inspectWithComposeJSON(true, false)}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
			case cmd.Args[0] == "pull":
				return DockerOutput{}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
			case cmd.Args[0] == "compose":
				seenComposeArgs = append([]string(nil), cmd.Args...)
				if cmd.Stdin != nil {
					b, _ := io.ReadAll(cmd.Stdin)
					seenYAML = string(b)
				}
				return DockerOutput{}, nil
			case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
				return DockerOutput{Stdout: []byte("true\n")}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "probe"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"sandbox_ok":true,"prompts":0}`)}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "health"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"mode":"vps","secrets":[{"name":"GH_KEY","source":"env","readiness":"present"}]}`)}, nil
			}
			return DockerOutput{}, nil
		},
	}

	u := &ContainerUpgrader{
		Runner:     runner,
		FileExists: func(string) bool { return true },
	}
	res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.Status != "upgraded" || res.Mode != ModeDockerCompose || res.SecretsMode != "vps" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if inspectCount < 2 {
		t.Fatalf("expected post-cutover InspectContainer check, inspectCount = %d", inspectCount)
	}
	joined := strings.Join(seenComposeArgs, " ")
	for _, want := range []string{
		"--project-directory /srv/auto-review",
		"-f /srv/auto-review/docker-compose.yml",
		"--env-file /srv/auto-review/.env",
		"-f - up -d --no-build --pull never --force-recreate --no-deps auto-review",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("compose args missing %q\ngot: %s", want, joined)
		}
	}
	var doc map[string]map[string]map[string]string
	if err := yaml.Unmarshal([]byte(seenYAML), &doc); err != nil {
		t.Fatalf("compose stdin override is invalid YAML: %v\n%s", err, seenYAML)
	}
	if got := doc["services"]["auto-review"]["image"]; got != "ghcr.io/hanzhad/pr-auto-review:2.4.0" {
		t.Fatalf("override image = %q, want ghcr.io/hanzhad/pr-auto-review:2.4.0", got)
	}
}

func TestContainerUpgraderRollbackAndDoubleFailure(t *testing.T) {
	t.Run("docker-run rollback on probe failure runs best-effort health", func(t *testing.T) {
		var rolledBackHealth bool
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					return DockerOutput{Stdout: composeEquivalentContainerJSON("auto-review")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
				case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
					return DockerOutput{Stdout: []byte("false\n")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "health"):
					rolledBackHealth = true
					return DockerOutput{Stdout: []byte(`{"ok":true,"mode":"ram","secrets":[{"name":"RAM_KEY","source":"ram","readiness":"missing"}]}`)}, nil
				}
				return DockerOutput{}, nil
			},
		}
		u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return false }}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if !errors.Is(err, ErrProbeFailed) {
			t.Fatalf("err = %v, want ErrProbeFailed", err)
		}
		if res.Status != "rolled_back" || !res.RolledBack {
			t.Fatalf("unexpected rollback result: %+v", res)
		}
		if !rolledBackHealth || !slices.Equal(res.MissingSecrets, []string{"RAM_KEY"}) {
			t.Fatalf("expected best-effort health on rollback, got rolledBackHealth=%v missing=%v", rolledBackHealth, res.MissingSecrets)
		}
	})

	t.Run("docker-compose rollback on perimeter violation preserves stopped state", func(t *testing.T) {
		inspectCount := 0
		var composeCalls int
		var startCalled bool
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "compose" && len(cmd.Args) == 2 && cmd.Args[1] == "version":
					return DockerOutput{Stdout: []byte("Docker Compose version v2.29.0")}, nil
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					inspectCount++
					// First inspect: stopped & safe. Post-cutover inspect: drifted to privileged.
					return DockerOutput{Stdout: inspectWithComposeJSON(false, inspectCount >= 2)}, nil
				case cmd.Args[0] == "compose":
					composeCalls++
					return DockerOutput{}, nil
				case cmd.Args[0] == "start":
					startCalled = true
					return DockerOutput{}, nil
				}
				return DockerOutput{}, nil
			},
		}
		u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return true }}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if !errors.Is(err, ErrPerimeterViolation) {
			t.Fatalf("err = %v, want ErrPerimeterViolation", err)
		}
		if res.Status != "rolled_back" || !res.RolledBack {
			t.Fatalf("unexpected rollback result: %+v", res)
		}
		if composeCalls < 2 {
			t.Fatalf("expected compose rollback call, got %d", composeCalls)
		}
		if startCalled {
			t.Fatal("rollback must not start a container that was originally stopped")
		}
	})

	t.Run("double failure returns ErrRollbackFailed", func(t *testing.T) {
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					return DockerOutput{Stdout: composeEquivalentContainerJSON("auto-review")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
				case cmd.Args[0] == "start":
					return DockerOutput{Stderr: []byte("boom"), ExitCode: 1}, errors.New("start failed")
				case cmd.Args[0] == "rename":
					if cmd.Args[1] != "auto-review" {
						return DockerOutput{Stderr: []byte("restore failed"), ExitCode: 1}, errors.New("restore failed")
					}
				}
				return DockerOutput{}, nil
			},
		}
		u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return false }}
		_, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if !errors.Is(err, ErrRollbackFailed) {
			t.Fatalf("err = %v, want ErrRollbackFailed", err)
		}
	})
}
