package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func containerJSONWithImageAndRuntimeMount(name, imageID string, namedRuntime, privileged bool) []byte {
	tmpfs := map[string]string{
		"/tmp":           "",
		"/home/reviewer": "size=512M,mode=0700,uid=10001,gid=10001",
	}
	mounts := []map[string]any{
		{"Type": "tmpfs", "Destination": "/home/reviewer", "RW": true},
		{"Type": "tmpfs", "Destination": "/home/rv", "RW": true},
		{"Type": "volume", "Name": "auto-review-state", "Source": "/var/lib/docker/volumes/auto-review-state/_data", "Destination": "/var/lib/auto-review", "RW": true},
		{"Type": "volume", "Name": "auto-review-clones", "Source": "/var/lib/docker/volumes/auto-review-clones/_data", "Destination": "/var/lib/auto-review/clones", "RW": true},
		{"Type": "volume", "Name": "auto-review-material", "Source": "/var/lib/docker/volumes/auto-review-material/_data", "Destination": "/var/cache/auto-review-material", "RW": false},
	}
	if namedRuntime {
		mounts = append(mounts, map[string]any{
			"Type":        "volume",
			"Name":        "auto-review-runtime",
			"Source":      "/var/lib/docker/volumes/auto-review-runtime/_data",
			"Destination": "/run/auto-review",
			"RW":          true,
		})
	} else {
		tmpfs["/run/auto-review"] = "size=32M,mode=0700,uid=10001,gid=10001"
	}
	payload := []map[string]any{
		{
			"Id":    "abc123def456",
			"Name":  "/" + name,
			"Image": imageID,
			"State": map[string]any{"Running": true},
			"Config": map[string]any{
				"Image": "ghcr.io/hanzhad/pr-auto-review:2.3.0",
				"User":  "0",
				"Env": []string{
					"AUTO_REVIEW_CONFIG=/var/lib/auto-review/config.yaml",
				},
				"Labels": map[string]string{
					"com.docker.compose.project":      "pr-auto-review",
					"com.docker.compose.service":      "auto-review",
					"org.opencontainers.image.source": "https://github.com/hanzhad/pr-auto-review",
				},
			},
			"HostConfig": map[string]any{
				"Init":           true,
				"Privileged":     privileged,
				"ReadonlyRootfs": true,
				"CapDrop":        []string{"ALL"},
				"CapAdd":         []string{"SETUID", "SETGID"},
				"SecurityOpt":    []string{"no-new-privileges:true"},
				"NetworkMode":    "app-net",
				"RestartPolicy":  map[string]any{"Name": "unless-stopped", "MaximumRetryCount": 5},
				"Tmpfs":          tmpfs,
			},
			"Mounts": mounts,
			"NetworkSettings": map[string]any{
				"Networks": map[string]any{
					"app-net": map[string]any{},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func TestPruneSupersededImages(t *testing.T) {
	t.Run("prunes superseded repo and local tags only", func(t *testing.T) {
		listing := strings.Join([]string{
			"ghcr.io/hanzhad/pr-auto-review:2.4.0\tsha256:active111",
			"ghcr.io/hanzhad/pr-auto-review:2.4\tsha256:active111",
			"ghcr.io/hanzhad/pr-auto-review:2.3.0\tsha256:old222",
			"ghcr.io/hanzhad/pr-auto-review:2.2.0\tsha256:old333",
			"auto-review:local\tsha256:oldlocal444",
			"ubuntu:24.04\tsha256:ubuntu555",
			"postgres:16\tsha256:pg666",
			"ghcr.io/hanzhad/pr-auto-review:<none>\tsha256:dangling777",
			"ghcr.io/hanzhad/pr-auto-review:<none>\tsha256:dangling777",
			"auto-review:<none>\tsha256:active111",
		}, "\n") + "\n"

		var rmiTargets []string
		wantImagesArgs := []string{"images", "--no-trunc", "--format", "{{.Repository}}:{{.Tag}}\t{{.ID}}"}
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				if slices.Equal(cmd.Args, wantImagesArgs) {
					return DockerOutput{Stdout: []byte(listing)}, nil
				}
				if len(cmd.Args) == 2 && cmd.Args[0] == "rmi" {
					rmiTargets = append(rmiTargets, cmd.Args[1])
					return DockerOutput{}, nil
				}
				t.Fatalf("unexpected docker command: %v", cmd.Args)
				return DockerOutput{}, nil
			},
		}

		pruned, warnings := PruneSupersededImages(context.Background(), runner, "ghcr.io/hanzhad/pr-auto-review", "sha256:active111")
		want := []string{
			"auto-review:local",
			"ghcr.io/hanzhad/pr-auto-review:2.2.0",
			"ghcr.io/hanzhad/pr-auto-review:2.3.0",
			"sha256:dangling777",
		}
		if !slices.Equal(rmiTargets, want) {
			t.Fatalf("rmi targets = %v, want %v", rmiTargets, want)
		}
		if !slices.Equal(pruned, want) {
			t.Fatalf("pruned = %v, want %v", pruned, want)
		}
		if len(warnings) != 0 {
			t.Fatalf("warnings = %v, want empty", warnings)
		}
	})

	t.Run("empty activeImageID is a no-op", func(t *testing.T) {
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				t.Fatalf("expected no docker calls for empty activeImageID, got %v", cmd.Args)
				return DockerOutput{}, nil
			},
		}
		pruned, warnings := PruneSupersededImages(context.Background(), runner, "ghcr.io/hanzhad/pr-auto-review", "")
		if len(pruned) != 0 || len(warnings) != 0 || len(runner.calls) != 0 {
			t.Fatalf("expected no-op, got pruned=%v warnings=%v calls=%d", pruned, warnings, len(runner.calls))
		}
	})

	t.Run("rmi error becomes warning without aborting remaining targets", func(t *testing.T) {
		listing := strings.Join([]string{
			"ghcr.io/hanzhad/pr-auto-review:2.3.0\tsha256:old222",
			"auto-review:local\tsha256:oldlocal444",
		}, "\n") + "\n"

		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				if cmd.Args[0] == "images" {
					return DockerOutput{Stdout: []byte(listing)}, nil
				}
				if cmd.Args[0] == "rmi" && cmd.Args[1] == "ghcr.io/hanzhad/pr-auto-review:2.3.0" {
					return DockerOutput{Stderr: []byte("image is being used"), ExitCode: 1}, errors.New("exit 1")
				}
				return DockerOutput{}, nil
			},
		}

		pruned, warnings := PruneSupersededImages(context.Background(), runner, "ghcr.io/hanzhad/pr-auto-review", "sha256:active111")
		if !slices.Equal(pruned, []string{"auto-review:local"}) {
			t.Fatalf("pruned = %v, want [auto-review:local]", pruned)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "ghcr.io/hanzhad/pr-auto-review:2.3.0") {
			t.Fatalf("warnings = %v, want warning for ghcr.io/hanzhad/pr-auto-review:2.3.0", warnings)
		}
	})
}

func TestContainerUpgraderPrunesAfterCutoverAndProbe(t *testing.T) {
	t.Run("prunes superseded images after inspect, probe, and backup rm", func(t *testing.T) {
		var order []string
		inspectCount := 0
		listing := strings.Join([]string{
			"ghcr.io/hanzhad/pr-auto-review:2.4.0\tsha256:newimg",
			"ghcr.io/hanzhad/pr-auto-review:2.3.0\tsha256:oldimg",
			"auto-review:local\tsha256:oldlocal",
		}, "\n") + "\n"

		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					inspectCount++
					imgID := "sha256:oldimg"
					if inspectCount >= 2 {
						imgID = "sha256:newimg"
					}
					return DockerOutput{Stdout: containerJSONWithImageAndRuntimeMount("auto-review", imgID, false, false)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
				case cmd.Args[0] == "pull":
					order = append(order, "pull")
				case cmd.Args[0] == "stop":
					order = append(order, "stop")
				case cmd.Args[0] == "rename":
					order = append(order, "rename")
				case cmd.Args[0] == "create":
					order = append(order, "create")
				case cmd.Args[0] == "start":
					order = append(order, "start")
				case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
					return DockerOutput{Stdout: []byte("true\n")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "probe"):
					order = append(order, "probe")
					return DockerOutput{Stdout: []byte(`{"ok":true,"sandbox_ok":true,"prompts":0}`)}, nil
				case cmd.Args[0] == "rm":
					order = append(order, "rm")
				case cmd.Args[0] == "images":
					order = append(order, "images")
					return DockerOutput{Stdout: []byte(listing)}, nil
				case cmd.Args[0] == "rmi":
					order = append(order, "rmi:"+cmd.Args[1])
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "health"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"mode":"ram","secrets":[]}`)}, nil
				}
				return DockerOutput{}, nil
			},
		}

		u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return false }}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if res.Status != "upgraded" || !res.ProbeOK || res.RolledBack {
			t.Fatalf("unexpected result: %+v", res)
		}
		wantOrder := []string{
			"pull", "stop", "rename", "create", "start", "probe", "rm", "images",
			"rmi:auto-review:local", "rmi:ghcr.io/hanzhad/pr-auto-review:2.3.0",
		}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("order = %v, want %v", order, wantOrder)
		}
		wantPruned := []string{"auto-review:local", "ghcr.io/hanzhad/pr-auto-review:2.3.0"}
		if !slices.Equal(res.PrunedImages, wantPruned) {
			t.Fatalf("PrunedImages = %v, want %v", res.PrunedImages, wantPruned)
		}
	})

	t.Run("rmi failure becomes warning without rollback", func(t *testing.T) {
		inspectCount := 0
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					inspectCount++
					imgID := "sha256:oldimg"
					if inspectCount >= 2 {
						imgID = "sha256:newimg"
					}
					return DockerOutput{Stdout: containerJSONWithImageAndRuntimeMount("auto-review", imgID, false, false)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
				case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
					return DockerOutput{Stdout: []byte("true\n")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "probe"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"sandbox_ok":true,"prompts":0}`)}, nil
				case cmd.Args[0] == "images":
					return DockerOutput{Stdout: []byte("ghcr.io/hanzhad/pr-auto-review:2.3.0\tsha256:oldimg\n")}, nil
				case cmd.Args[0] == "rmi":
					return DockerOutput{Stderr: []byte("conflict"), ExitCode: 1}, errors.New("exit 1")
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "health"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"mode":"ram","secrets":[]}`)}, nil
				}
				return DockerOutput{}, nil
			},
		}

		u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return false }}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if err != nil {
			t.Fatalf("Execute must not fail on rmi error, got: %v", err)
		}
		if res.Status != "upgraded" || res.RolledBack {
			t.Fatalf("expected upgraded without rollback, got: %+v", res)
		}
		if len(res.Warnings) == 0 {
			t.Fatalf("expected warning for rmi failure, got empty Warnings")
		}
	})
}

func TestContainerUpgraderDoesNotPruneOnRollback(t *testing.T) {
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
			case cmd.Args[0] == "images" || cmd.Args[0] == "rmi":
				t.Fatalf("must not prune images on rollback: %v", cmd.Args)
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
}

func TestContainerUpgraderNamedRuntimeVolumeHold(t *testing.T) {
	wantHoldRun := []string{
		"run", "-d", "--rm",
		"--name", "auto-review-runtime-hold",
		"--entrypoint", "/bin/sleep",
		"--mount", "type=volume,source=auto-review-runtime,target=/run/auto-review,readonly",
		"ghcr.io/hanzhad/pr-auto-review:2.4.0", "120",
	}
	wantHoldRM := []string{"rm", "-f", "auto-review-runtime-hold"}

	t.Run("starts hold container before stop and removes it after probe", func(t *testing.T) {
		var order []string
		var gotHoldRun []string
		var gotHoldRM []string
		inspectCount := 0

		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					inspectCount++
					imgID := "sha256:oldimg"
					if inspectCount >= 2 {
						imgID = "sha256:newimg"
					}
					return DockerOutput{Stdout: containerJSONWithImageAndRuntimeMount("auto-review", imgID, true, false)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
				case cmd.Args[0] == "run":
					order = append(order, "hold-run")
					gotHoldRun = append([]string(nil), cmd.Args...)
				case cmd.Args[0] == "stop":
					order = append(order, "stop")
				case cmd.Args[0] == "rename":
					order = append(order, "rename")
				case cmd.Args[0] == "create":
					order = append(order, "create")
				case cmd.Args[0] == "start":
					order = append(order, "start")
				case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
					return DockerOutput{Stdout: []byte("true\n")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "probe"):
					order = append(order, "probe")
					return DockerOutput{Stdout: []byte(`{"ok":true,"sandbox_ok":true,"prompts":0}`)}, nil
				case cmd.Args[0] == "rm" && slices.Contains(cmd.Args, "auto-review-runtime-hold"):
					order = append(order, "hold-rm")
					gotHoldRM = append([]string(nil), cmd.Args...)
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "health"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"mode":"ram","secrets":[]}`)}, nil
				}
				return DockerOutput{}, nil
			},
		}

		u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return false }}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if res.Status != "upgraded" || !res.SecretsPreserved {
			t.Fatalf("unexpected result: status=%q SecretsPreserved=%v", res.Status, res.SecretsPreserved)
		}
		if !slices.Equal(gotHoldRun, wantHoldRun) {
			t.Fatalf("hold run args = %v, want %v", gotHoldRun, wantHoldRun)
		}
		if !slices.Equal(gotHoldRM, wantHoldRM) {
			t.Fatalf("hold rm args = %v, want %v", gotHoldRM, wantHoldRM)
		}
		wantOrder := []string{"hold-run", "stop", "rename", "create", "start", "probe", "hold-rm"}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("order = %v, want %v", order, wantOrder)
		}
	})

	t.Run("removes hold container on rollback", func(t *testing.T) {
		var holdStarted, holdRemoved bool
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
					holdStarted = true
				case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
					return DockerOutput{Stdout: []byte("false\n")}, nil
				case cmd.Args[0] == "rm" && slices.Equal(cmd.Args, wantHoldRM):
					holdRemoved = true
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
		if !holdStarted || !holdRemoved {
			t.Fatalf("hold lifecycle mismatch: started=%v removed=%v", holdStarted, holdRemoved)
		}
	})
}

func TestContainerUpgraderAnonymousTmpfsSkipsHold(t *testing.T) {
	inspectCount := 0
	runner := &scriptedDockerRunner{
		fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
			switch {
			case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
				inspectCount++
				imgID := "sha256:oldimg"
				if inspectCount >= 2 {
					imgID = "sha256:newimg"
				}
				return DockerOutput{Stdout: containerJSONWithImageAndRuntimeMount("auto-review", imgID, false, false)}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
			case cmd.Args[0] == "run":
				t.Fatalf("must not start hold container for anonymous tmpfs: %v", cmd.Args)
			case cmd.Args[0] == "rm" && slices.Contains(cmd.Args, "auto-review-runtime-hold"):
				t.Fatalf("must not remove hold container for anonymous tmpfs: %v", cmd.Args)
			case cmd.Args[0] == "inspect" && slices.Contains(cmd.Args, "{{.State.Running}}"):
				return DockerOutput{Stdout: []byte("true\n")}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "probe"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"sandbox_ok":true,"prompts":0}`)}, nil
			case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "health"):
				return DockerOutput{Stdout: []byte(`{"ok":true,"mode":"ram","secrets":[]}`)}, nil
			}
			return DockerOutput{}, nil
		},
	}

	u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return false }}
	res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.Status != "upgraded" || res.SecretsPreserved {
		t.Fatalf("expected upgraded with SecretsPreserved=false, got status=%q SecretsPreserved=%v", res.Status, res.SecretsPreserved)
	}
}

func TestDockerComposeUsesNamedRuntimeTmpfsVolume(t *testing.T) {
	raw, err := os.ReadFile("../../docker-compose.yml")
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	var doc struct {
		Services map[string]struct {
			Tmpfs   []string `yaml:"tmpfs"`
			Volumes []string `yaml:"volumes"`
		} `yaml:"services"`
		Volumes map[string]struct {
			Driver     string            `yaml:"driver"`
			DriverOpts map[string]string `yaml:"driver_opts"`
		} `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}
	svc, ok := doc.Services["auto-review"]
	if !ok {
		t.Fatal("missing services.auto-review")
	}
	for _, entry := range svc.Tmpfs {
		if strings.HasPrefix(entry, "/run/auto-review") {
			t.Fatalf("services.auto-review.tmpfs must not contain /run/auto-review, found %q", entry)
		}
	}
	if !slices.Contains(svc.Volumes, "auto-review-runtime:/run/auto-review") {
		t.Fatalf("services.auto-review.volumes = %v, want auto-review-runtime:/run/auto-review", svc.Volumes)
	}
	vol, ok := doc.Volumes["auto-review-runtime"]
	if !ok {
		t.Fatal("missing volumes.auto-review-runtime")
	}
	if vol.Driver != "local" {
		t.Fatalf("driver = %q, want local", vol.Driver)
	}
	wantOpts := map[string]string{
		"type":   "tmpfs",
		"device": "tmpfs",
		"o":      "size=32m,uid=10001,gid=10001,mode=0700",
	}
	for k, want := range wantOpts {
		if got := vol.DriverOpts[k]; got != want {
			t.Fatalf("driver_opts[%q] = %q, want %q", k, got, want)
		}
	}
}
