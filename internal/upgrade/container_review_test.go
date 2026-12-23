package upgrade

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestContainerUpgraderRollbackBeforeRenameNeverDeletesOriginal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failCmd   string
		wantStart bool
	}{
		{name: "stop failure", failCmd: "stop", wantStart: false},
		{name: "stale backup rename failure", failCmd: "rename", wantStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var restarted bool
			runner := &scriptedDockerRunner{
				fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
					switch {
					case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
						return DockerOutput{Stdout: composeEquivalentContainerJSON("auto-review")}, nil
					case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
						return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
					case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "status"):
						return DockerOutput{Stdout: []byte(`{"ok":true,"phase":"idle","active":[],"queued":[]}`)}, nil
					case cmd.Args[0] == tc.failCmd:
						return DockerOutput{Stderr: []byte("failed"), ExitCode: 1}, errors.New("boom")
					case cmd.Args[0] == "rm":
						t.Fatalf("must not remove original container before rename: %v", cmd.Args)
					case cmd.Args[0] == "rename" && cmd.Args[1] == "auto-review-prev":
						t.Fatalf("must not rename stale backup before rename succeeded: %v", cmd.Args)
					case cmd.Args[0] == "start":
						restarted = true
					}
					return DockerOutput{}, nil
				},
			}
			u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return false }}
			res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
			if !errors.Is(err, ErrCutoverFailed) {
				t.Fatalf("err = %v, want ErrCutoverFailed", err)
			}
			if res.Status != "rolled_back" || !res.RolledBack {
				t.Fatalf("unexpected result: %+v", res)
			}
			if restarted != tc.wantStart {
				t.Fatalf("restarted = %v, want %v", restarted, tc.wantStart)
			}
		})
	}
}

func TestContainerUpgraderScrubsSecretsInStderr(t *testing.T) {
	bearer := "synthetic-bearer-secret-999"
	ghp := "ghp_" + strings.Repeat("A", 36)
	t.Run("pull stderr bearer redacted", func(t *testing.T) {
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					return DockerOutput{Stdout: composeEquivalentContainerJSON("auto-review")}, nil
				case cmd.Args[0] == "exec" && slices.Contains(cmd.Args, "version"):
					return DockerOutput{Stdout: []byte(`{"ok":true,"version":"v2.3.0"}`)}, nil
				case cmd.Args[0] == "pull":
					return DockerOutput{Stderr: []byte("Authorization: Bearer " + bearer), ExitCode: 1}, errors.New("exit 1")
				}
				return DockerOutput{}, nil
			},
		}
		u := &ContainerUpgrader{Runner: runner}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if !errors.Is(err, ErrImagePullFailed) {
			t.Fatalf("err = %v, want ErrImagePullFailed", err)
		}
		if strings.Contains(err.Error(), bearer) || strings.Contains(res.Error, bearer) {
			t.Fatalf("bearer token leaked in error: err=%q res.Error=%q", err.Error(), res.Error)
		}
	})

	t.Run("compose up stderr token redacted", func(t *testing.T) {
		runner := &scriptedDockerRunner{
			fn: func(_ int, cmd DockerCmd) (DockerOutput, error) {
				switch {
				case cmd.Args[0] == "compose" && len(cmd.Args) == 2 && cmd.Args[1] == "version":
					return DockerOutput{Stdout: []byte("Docker Compose version v2.29.0")}, nil
				case cmd.Args[0] == "inspect" && cmd.Args[2] == "container":
					return DockerOutput{Stdout: inspectWithComposeJSON(false, false)}, nil
				case cmd.Args[0] == "compose":
					return DockerOutput{Stderr: []byte("login failed with token " + ghp), ExitCode: 1}, errors.New("exit 1")
				}
				return DockerOutput{}, nil
			},
		}
		u := &ContainerUpgrader{Runner: runner, FileExists: func(string) bool { return true }}
		res, err := u.Execute(context.Background(), testOpts("v2.4.0"))
		if err == nil {
			t.Fatal("expected compose failure")
		}
		if strings.Contains(err.Error(), ghp) || strings.Contains(res.Error, ghp) {
			t.Fatalf("token leaked in error: err=%q res.Error=%q", err.Error(), res.Error)
		}
	})
}
