package hostproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/secret"
)

const maxStderrTailBytes = 4096

var proxiedCommands = map[string]struct{}{
	"status":  {},
	"health":  {},
	"probe":   {},
	"tick":    {},
	"check":   {},
	"repo":    {},
	"secret":  {},
	"version": {},
}

// ExecRequest describes a single docker exec invocation.
type ExecRequest struct {
	Container   string
	Args        []string
	Interactive bool
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
}

// ExecResult reports the exit code, stdout byte count, and scrubbed stderr tail.
type ExecResult struct {
	ExitCode    int
	StdoutBytes int64
	StderrTail  string
}

// Runner abstracts docker binary lookup and execution for unit testing.
type Runner interface {
	LookPath() error
	Exec(ctx context.Context, req ExecRequest) (int, error)
}

// OSDockerRunner executes docker commands via os/exec.
type OSDockerRunner struct{}

// LookPath checks that the docker binary is available in PATH.
func (OSDockerRunner) LookPath() error {
	_, err := exec.LookPath("docker")
	return err
}

// Exec runs docker exec without allocating a PTY and forwards exit codes verbatim.
func (OSDockerRunner) Exec(ctx context.Context, req ExecRequest) (int, error) {
	argv := BuildExecArgs(req.Container, req.Interactive, req.Args)
	cmd := exec.CommandContext(ctx, "docker", argv...)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 3 * time.Second
	if req.Interactive {
		cmd.Stdin = req.Stdin
	} else {
		cmd.Stdin = nil
	}
	cmd.Stdout = req.Stdout
	cmd.Stderr = req.Stderr

	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return exitErr.ExitCode(), nil
	}
	return 0, err
}

// Proxy forwards eligible CLI subcommands to a running container via Runner.
type Proxy struct {
	Runner   Runner
	Scrubber *secret.Scrubber
}

// ShouldProxy reports whether cmd with args should be proxied to the container.
// Subcommand help requests stay local so operators can inspect usage when stopped.
func ShouldProxy(cmd string, args []string) bool {
	if _, ok := proxiedCommands[cmd]; !ok {
		return false
	}
	if len(args) > 0 && args[0] == "help" {
		return false
	}
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--help" || a == "-h" {
			return false
		}
	}
	return true
}

// BuildExecArgs constructs the docker exec argument list without -t/--tty.
func BuildExecArgs(container string, interactive bool, args []string) []string {
	argv := make([]string, 0, len(args)+4)
	argv = append(argv, "exec")
	if interactive {
		argv = append(argv, "-i")
	}
	argv = append(argv, container, "auto-review")
	argv = append(argv, args...)
	return argv
}

// Exec proxies subcmd and args into container. It returns a non-nil error only
// for pre-exec or launch failures; child exit codes (including 125/126/127) are
// returned in ExecResult.ExitCode with a nil error.
func (p *Proxy) Exec(ctx context.Context, container, subcmd string, args []string, stdin io.Reader, stdout, stderr io.Writer) (ExecResult, error) {
	runner := p.Runner
	if runner == nil {
		runner = OSDockerRunner{}
	}
	if err := runner.LookPath(); err != nil {
		return ExecResult{}, fmt.Errorf("docker unavailable: %w", err)
	}

	interactive := subcmd == "secret"
	fullArgs := make([]string, 0, 1+len(args))
	fullArgs = append(fullArgs, subcmd)
	fullArgs = append(fullArgs, args...)

	var childStdin io.Reader
	if interactive {
		childStdin = stdin
	}

	cw := &countingWriter{w: stdout}
	tail := &tailCaptureWriter{w: stderr, limit: maxStderrTailBytes}

	code, err := runner.Exec(ctx, ExecRequest{
		Container:   container,
		Args:        fullArgs,
		Interactive: interactive,
		Stdin:       childStdin,
		Stdout:      cw,
		Stderr:      tail,
	})

	scrubber := p.Scrubber
	if scrubber == nil {
		scrubber = secret.NewScrubber()
	}
	scrubbedTail := scrubber.Scrub(string(tail.buf))

	if err != nil {
		return ExecResult{StdoutBytes: cw.n, StderrTail: scrubbedTail}, err
	}
	return ExecResult{
		ExitCode:    code,
		StdoutBytes: cw.n,
		StderrTail:  scrubbedTail,
	}, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.w == nil {
		c.n += int64(len(p))
		return len(p), nil
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type tailCaptureWriter struct {
	w     io.Writer
	limit int
	buf   []byte
}

func (t *tailCaptureWriter) Write(p []byte) (int, error) {
	t.appendTail(p)
	if t.w == nil {
		return len(p), nil
	}
	return t.w.Write(p)
}

func (t *tailCaptureWriter) appendTail(p []byte) {
	if t.limit <= 0 || len(p) == 0 {
		return
	}
	if len(p) >= t.limit {
		t.buf = append(t.buf[:0], p[len(p)-t.limit:]...)
		return
	}
	overflow := len(t.buf) + len(p) - t.limit
	if overflow > 0 {
		copy(t.buf, t.buf[overflow:])
		t.buf = t.buf[:len(t.buf)-overflow]
	}
	t.buf = append(t.buf, p...)
}
