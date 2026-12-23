package upgrade

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
)

type DockerCmd struct {
	Args, Env []string
	Stdin     io.Reader
}
type DockerOutput struct {
	Stdout, Stderr []byte
	ExitCode       int
}
type DockerRunner interface {
	Run(ctx context.Context, cmd DockerCmd) (DockerOutput, error)
}
type ExecDockerRunner struct{}

func (ExecDockerRunner) Run(ctx context.Context, cmd DockerCmd) (DockerOutput, error) {
	c := exec.CommandContext(ctx, "docker", cmd.Args...)
	c.Env, c.Stdin = mergeEnv(os.Environ(), cmd.Env), cmd.Stdin
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err := c.Run()
	out := DockerOutput{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if err != nil {
		out.ExitCode = -1
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			out.ExitCode = ee.ExitCode()
		}
	}
	return out, err
}

func mergeEnv(base, overlay []string) []string {
	m, order := map[string]string{}, make([]string, 0, len(base)+len(overlay))
	for _, list := range [][]string{base, overlay} {
		for _, kv := range list {
			if k, _, ok := strings.Cut(kv, "="); ok && k != "" {
				if _, seen := m[k]; !seen {
					order = append(order, k)
				}
				m[k] = kv
			}
		}
	}
	out := make([]string, len(order))
	for i, k := range order {
		out[i] = m[k]
	}
	return out
}

func scrubStderr(b []byte) string {
	s := scrubWith(nil, strings.TrimSpace(strings.ReplaceAll(string(b), "\n", " ")))
	return s[:min(len(s), 240)]
}
