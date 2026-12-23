package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

func composeContainerJSONWithNamedRuntime(name, imageID string) []byte {
	payload := []map[string]any{
		{
			"Id":    "oldcontainerid",
			"Name":  "/" + name,
			"Image": imageID,
			"State": map[string]any{"Running": true},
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
				"Privileged":     false,
				"ReadonlyRootfs": true,
				"CapDrop":        []string{"ALL"},
				"CapAdd":         []string{"SETUID", "SETGID"},
				"SecurityOpt":    []string{"no-new-privileges:true"},
			},
			"Mounts": []map[string]any{
				{
					"Type":        "volume",
					"Name":        "auto-review-runtime",
					"Source":      "/var/lib/docker/volumes/auto-review-runtime/_data",
					"Destination": "/run/auto-review",
					"RW":          true,
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func TestContainerUpgraderReleasesHoldAfterRollback(t *testing.T) {
	wantHoldRM := []string{"rm", "-f", "auto-review-runtime-hold"}

	t.Run("docker run fallback releases hold after rollback start", func(t *testing.T) {
		var order []string
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					return DockerOutput{Stdout: containerJSONWithImageAndRuntimeMount("auto-review", "sha256:oldimg", true, false)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
				case cmd.Args[0] == "run":
					order = append(order, "hold-run")
				case cmd.Args[0] == "stop":
					order = append(order, "stop")
				case cmd.Args[0] == "rename":
					order = append(order, "rename:"+cmd.Args[1]+"->"+cmd.Args[2])
				case cmd.Args[0] == "create":
					order = append(order, "create")
				case cmd.Args[0] == "start":
					order = append(order, "start")
				case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
					return DockerOutput{Stdout: []byte("false\n")}, nil
				case slices.Equal(cmd.Args, wantHoldRM):
					order = append(order, "hold-rm")
				case cmd.Args[0] == "rm":
					order = append(order, "rm:"+cmd.Args[len(cmd.Args)-1])
				}
				return DockerOutput{}, nil
			},
		}

		u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return false }}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if !errors.Is(err, ErrProbeFailed) {
			t.Fatalf("err = %v, want ErrProbeFailed", err)
		}
		if res.Mode != ModeDockerRunFallback || !res.RolledBack || res.Status != "rolled_back" {
			t.Fatalf("unexpected result: %+v", res)
		}
		wantOrder := []string{
			"hold-run",
			"stop",
			"rename:auto-review->auto-review-prev",
			"create",
			"start",
			"rm:auto-review",
			"rename:auto-review-prev->auto-review",
			"start",
			"hold-rm",
		}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("order = %v, want %v", order, wantOrder)
		}
	})

	t.Run("docker compose releases hold after rollback compose up", func(t *testing.T) {
		var order []string
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					return DockerOutput{Stdout: composeContainerJSONWithNamedRuntime("auto-review", "sha256:oldimg")}, nil
				case cmd.Args[0] == "compose" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte("Docker Compose version v2.29.0\n")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
				case cmd.Args[0] == "run":
					order = append(order, "hold-run")
				case cmd.Args[0] == "compose" && slices.Contains(cmd.Args, "up"):
					order = append(order, "compose-up")
				case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
					return DockerOutput{Stdout: []byte("false\n")}, nil
				case slices.Equal(cmd.Args, wantHoldRM):
					order = append(order, "hold-rm")
				}
				return DockerOutput{}, nil
			},
		}

		u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return true }}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if !errors.Is(err, ErrProbeFailed) {
			t.Fatalf("err = %v, want ErrProbeFailed", err)
		}
		if res.Mode != ModeDockerCompose || !res.RolledBack || res.Status != "rolled_back" {
			t.Fatalf("unexpected result: %+v", res)
		}
		wantOrder := []string{"hold-run", "compose-up", "compose-up", "hold-rm"}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("order = %v, want %v", order, wantOrder)
		}
	})
}
