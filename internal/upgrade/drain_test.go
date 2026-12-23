package upgrade

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDrainContainerMultiPoll(t *testing.T) {
	responses := []string{
		`{"ok":true,"phase":"reviewing","active":[{"repo":"acme/app","pr":12},{"repo":"acme/app","pr":18}],"queued":[]}`,
		`{"ok":true,"phase":"reviewing","active":[{"repo":"acme/app","pr":18}],"queued":[]}`,
		`{"ok":true,"phase":"idle","active":[],"queued":[]}`,
	}
	poll := 0
	runner := &scriptedDockerRunner{
		fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
			if !slices.Equal(cmd.Args, []string{"exec", "auto-review", "auto-review", "status", "--json"}) {
				t.Fatalf("unexpected docker command: %v", cmd.Args)
			}
			out := responses[poll]
			poll++
			return DockerOutput{Stdout: []byte(out)}, nil
		},
	}

	res, err := DrainContainer(context.Background(), runner, DrainOptions{
		ContainerName: "auto-review",
		WasRunning:    true,
		Timeout:       200 * time.Millisecond,
		PollInterval:  time.Millisecond,
	})
	if err != nil {
		t.Fatalf("DrainContainer failed: %v", err)
	}
	if res.Skipped {
		t.Fatal("expected Skipped=false for running container")
	}
	if poll != 3 {
		t.Fatalf("status polls = %d, want 3", poll)
	}
	if len(res.Active) != 0 {
		t.Fatalf("final active = %v, want empty", res.Active)
	}
}

func TestDrainContainerTimeoutReturnsActiveWithoutStopping(t *testing.T) {
	runner := &scriptedDockerRunner{
		fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
			if len(cmd.Args) > 0 && cmd.Args[0] == "stop" {
				t.Fatalf("drain timeout must not call docker stop: %v", cmd.Args)
			}
			return DockerOutput{
				Stdout: []byte(`{"ok":true,"phase":"reviewing","active":[{"repo":"acme/app","pr":12}],"queued":[]}`),
			}, nil
		},
	}

	_, err := DrainContainer(context.Background(), runner, DrainOptions{
		ContainerName: "auto-review",
		WasRunning:    true,
		Timeout:       15 * time.Millisecond,
		PollInterval:  2 * time.Millisecond,
	})
	if !errors.Is(err, ErrDrainTimeout) {
		t.Fatalf("err = %v, want ErrDrainTimeout", err)
	}
	if !strings.Contains(err.Error(), "acme/app#12") {
		t.Fatalf("timeout error must include active repo#pr, got: %v", err)
	}
	for _, call := range runner.calls {
		if len(call.Args) > 0 && call.Args[0] == "stop" {
			t.Fatalf("unexpected docker stop call: %v", call.Args)
		}
	}
}

func TestDrainContainerBypassForceAndStopped(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wasRunning bool
		force      bool
	}{
		{"force skips drain", true, true},
		{"stopped container skips drain", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &scriptedDockerRunner{}
			res, err := DrainContainer(context.Background(), runner, DrainOptions{
				ContainerName: "auto-review",
				WasRunning:    tc.wasRunning,
				Force:         tc.force,
				Timeout:       50 * time.Millisecond,
				PollInterval:  time.Millisecond,
			})
			if err != nil {
				t.Fatalf("DrainContainer unexpected error: %v", err)
			}
			if !res.Skipped {
				t.Fatal("expected Skipped=true")
			}
			if len(runner.calls) != 0 {
				t.Fatalf("expected zero docker calls on bypass, got %d", len(runner.calls))
			}
		})
	}
}
