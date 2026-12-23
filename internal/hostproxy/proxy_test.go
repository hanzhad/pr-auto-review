package hostproxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type fakeRunner struct {
	lookPathErr error
	execFunc    func(ctx context.Context, req ExecRequest) (int, error)
	calls       []ExecRequest
}

func (f *fakeRunner) LookPath() error {
	return f.lookPathErr
}

func (f *fakeRunner) Exec(ctx context.Context, req ExecRequest) (int, error) {
	f.calls = append(f.calls, req)
	if f.execFunc != nil {
		return f.execFunc(ctx, req)
	}
	return 0, nil
}

func TestShouldProxyRoutingTable(t *testing.T) {
	proxied := []string{"status", "health", "probe", "tick", "check", "repo", "secret", "version"}
	for _, cmd := range proxied {
		if !ShouldProxy(cmd, []string{"--json"}) {
			t.Fatalf("expected ShouldProxy(%q, [--json]) == true", cmd)
		}
		for _, helpFlag := range []string{"--help", "-h", "help"} {
			if ShouldProxy(cmd, []string{helpFlag}) {
				t.Fatalf("expected ShouldProxy(%q, [%q]) == false (subcommand help stays local)", cmd, helpFlag)
			}
		}
	}

	localOnly := []string{"daemon", "upgrade", "help", "--help", "-h", "", "unknown"}
	for _, cmd := range localOnly {
		if ShouldProxy(cmd, nil) {
			t.Fatalf("expected ShouldProxy(%q, nil) == false", cmd)
		}
	}
}

func TestBuildExecArgsNeverUsesTTY(t *testing.T) {
	nonInteractive := BuildExecArgs("auto-review", false, []string{"status", "--json"})
	wantNonInteractive := []string{"exec", "auto-review", "auto-review", "status", "--json"}
	if !reflect.DeepEqual(nonInteractive, wantNonInteractive) {
		t.Fatalf("got %v, want %v", nonInteractive, wantNonInteractive)
	}

	interactive := BuildExecArgs("custom-box", true, []string{"secret", "set", "GITHUB_TOKEN"})
	wantInteractive := []string{"exec", "-i", "custom-box", "auto-review", "secret", "set", "GITHUB_TOKEN"}
	if !reflect.DeepEqual(interactive, wantInteractive) {
		t.Fatalf("got %v, want %v", interactive, wantInteractive)
	}

	for _, args := range [][]string{nonInteractive, interactive} {
		for _, forbidden := range []string{"-t", "--tty", "-it", "-ti"} {
			if slices.Contains(args, forbidden) {
				t.Fatalf("BuildExecArgs must never include %q, got %v", forbidden, args)
			}
		}
	}
}

func TestProxySecretStreamsRawStdinAndScrubsErrors(t *testing.T) {
	pemBody := "line1\nline2\nline3\n"
	fakeSecret := "synthetic-secret-value-for-scrub-test"
	var gotStdin string

	scrubber := secret.NewScrubber()
	scrubber.Add([]byte(fakeSecret))

	runner := &fakeRunner{
		execFunc: func(ctx context.Context, req ExecRequest) (int, error) {
			if !req.Interactive {
				t.Errorf("expected secret command to set Interactive=true")
			}
			if req.Stdin == nil {
				t.Errorf("expected secret command to forward non-nil Stdin")
				return 1, nil
			}
			b, err := io.ReadAll(req.Stdin)
			if err != nil {
				t.Errorf("read stdin: %v", err)
			}
			gotStdin = string(b)
			_, _ = io.WriteString(req.Stderr, "failed with secret "+fakeSecret+"\n")
			return 1, nil
		},
	}

	proxy := &Proxy{Runner: runner, Scrubber: scrubber}
	var stdout, stderr bytes.Buffer
	res, err := proxy.Exec(context.Background(), "auto-review", "secret", []string{"set", "APP_KEY"}, strings.NewReader(pemBody), &stdout, &stderr)
	if err != nil {
		t.Fatalf("expected nil pre-exec error on child exit 1, got %v", err)
	}
	if res.ExitCode != 1 {
		t.Fatalf("got ExitCode=%d, want 1", res.ExitCode)
	}
	if gotStdin != pemBody {
		t.Fatalf("stdin was altered: got %q, want %q", gotStdin, pemBody)
	}
	if strings.Contains(res.StderrTail, fakeSecret) {
		t.Fatalf("secret leaked in StderrTail: %q", res.StderrTail)
	}
	if !strings.Contains(res.StderrTail, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in StderrTail, got %q", res.StderrTail)
	}
}

func TestProxyNonSecretOmitsStdin(t *testing.T) {
	runner := &fakeRunner{
		execFunc: func(ctx context.Context, req ExecRequest) (int, error) {
			if req.Interactive {
				t.Errorf("expected Interactive=false for status command")
			}
			if req.Stdin != nil {
				t.Errorf("expected Stdin=nil for non-secret command")
			}
			if req.Container != "my-box" {
				t.Errorf("got Container=%q, want my-box", req.Container)
			}
			if !reflect.DeepEqual(req.Args, []string{"status", "--json"}) {
				t.Errorf("got Args=%v, want [status --json]", req.Args)
			}
			_, _ = io.WriteString(req.Stdout, `{"ok":true}`)
			return 0, nil
		},
	}

	proxy := &Proxy{Runner: runner}
	var stdout, stderr bytes.Buffer
	res, err := proxy.Exec(context.Background(), "my-box", "status", []string{"--json"}, strings.NewReader("should-not-pass"), &stdout, &stderr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("got ExitCode=%d, want 0", res.ExitCode)
	}
	if res.StdoutBytes != int64(len(`{"ok":true}`)) {
		t.Fatalf("got StdoutBytes=%d, want %d", res.StdoutBytes, len(`{"ok":true}`))
	}
}

func TestProxyForwardsExactExitCodes(t *testing.T) {
	for _, code := range []int{0, 1, 3, 4} {
		runner := &fakeRunner{
			execFunc: func(ctx context.Context, req ExecRequest) (int, error) {
				return code, nil
			},
		}
		proxy := &Proxy{Runner: runner}
		var stdout, stderr bytes.Buffer
		res, err := proxy.Exec(context.Background(), "auto-review", "check", []string{"--repo", "owner/repo"}, nil, &stdout, &stderr)
		if err != nil {
			t.Fatalf("code=%d: expected nil error, got %v", code, err)
		}
		if res.ExitCode != code {
			t.Fatalf("got ExitCode=%d, want %d", res.ExitCode, code)
		}
	}
}

func TestProxyDistinguishesPreExecErrorFromChildExitCode(t *testing.T) {
	t.Run("missing docker binary", func(t *testing.T) {
		runner := &fakeRunner{lookPathErr: errors.New("docker not found in PATH")}
		proxy := &Proxy{Runner: runner}
		var stdout, stderr bytes.Buffer
		_, err := proxy.Exec(context.Background(), "auto-review", "status", nil, nil, &stdout, &stderr)
		if err == nil {
			t.Fatalf("expected non-nil error when LookPath fails")
		}
		if len(runner.calls) != 0 {
			t.Fatalf("expected Exec not to be called when LookPath fails")
		}
	})

	t.Run("runner launch failure", func(t *testing.T) {
		runner := &fakeRunner{
			execFunc: func(ctx context.Context, req ExecRequest) (int, error) {
				return 0, errors.New("fork/exec failed")
			},
		}
		proxy := &Proxy{Runner: runner}
		var stdout, stderr bytes.Buffer
		_, err := proxy.Exec(context.Background(), "auto-review", "status", nil, nil, &stdout, &stderr)
		if err == nil {
			t.Fatalf("expected non-nil error for runner launch failure")
		}
	})

	t.Run("child exit 125 with zero stdout", func(t *testing.T) {
		runner := &fakeRunner{
			execFunc: func(ctx context.Context, req ExecRequest) (int, error) {
				_, _ = io.WriteString(req.Stderr, "No such container: auto-review\n")
				return 125, nil
			},
		}
		proxy := &Proxy{Runner: runner}
		var stdout, stderr bytes.Buffer
		res, err := proxy.Exec(context.Background(), "auto-review", "status", []string{"--json"}, nil, &stdout, &stderr)
		if err != nil {
			t.Fatalf("expected nil error for child exit 125, got %v", err)
		}
		if res.ExitCode != 125 || res.StdoutBytes != 0 {
			t.Fatalf("got ExitCode=%d StdoutBytes=%d, want 125 and 0", res.ExitCode, res.StdoutBytes)
		}
		if !strings.Contains(res.StderrTail, "No such container") {
			t.Fatalf("expected StderrTail to contain docker message, got %q", res.StderrTail)
		}
	})
}

func TestProxyBoundsStderrTail(t *testing.T) {
	largeStderr := strings.Repeat("x", 5000) + "TAIL_MARKER"
	runner := &fakeRunner{
		execFunc: func(ctx context.Context, req ExecRequest) (int, error) {
			_, _ = io.WriteString(req.Stderr, largeStderr)
			return 1, nil
		},
	}
	proxy := &Proxy{Runner: runner}
	var stdout, stderr bytes.Buffer
	res, err := proxy.Exec(context.Background(), "auto-review", "status", nil, nil, &stdout, &stderr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.StderrTail) > 4096 {
		t.Fatalf("StderrTail length %d exceeds 4096 byte bound", len(res.StderrTail))
	}
	if !strings.HasSuffix(res.StderrTail, "TAIL_MARKER") {
		t.Fatalf("expected StderrTail to retain suffix TAIL_MARKER")
	}
}
