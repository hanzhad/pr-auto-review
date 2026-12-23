package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/hostproxy"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

var (
	version           = "2.0.0-dev"
	insideContainerFn = hostproxy.InsideContainer
	runUpgradeFn      = cli.RunUpgrade
)

const usageText = `auto-review - sandboxed pull request auto-reviewer

Usage:
  auto-review <command> [flags]

Commands:
  daemon    Run continuous review loop and control.sock RPC server
  repo      Manage configured repositories (add, pause, resume, list)
  secret    Store write-only secrets (set, import)
  health    Check runtime directory, secret readiness, and forge profiles
  check     Check PR review status for a repository
  tick      Prepare and run a review tick
  status    Show scheduler and daemon status
  version   Print binary version
  probe     Verify embedded prompts, sandbox profile, and git ops
  upgrade   Upgrade container image and host CLI binary
  help      Show this help text

Flags:
  --container <name>  Target Docker container on host (default: auto-review)
  --local             Run command directly on host instead of proxying
  --json              Emit machine-readable JSON output
  --help              Show this help text
`

func main() {
	if fdStr := os.Getenv("AUTO_REVIEW_ASKPASS_FD"); fdStr != "" {
		os.Exit(runAskPass(fdStr, os.Args[1:], os.Stdout, os.Stderr))
	}
	if err := CheckContainerDockerSocket(filepath.Join("/var", "run", "docker.sock"), hostproxy.InsideContainer()); err != nil {
		os.Exit(cli.Fail(cli.HasJSONFlag(os.Args[1:]), os.Stdout, os.Stderr, err.Error()))
	}
	if err := dropContainerPrivileges(); err != nil {
		os.Exit(cli.Fail(cli.HasJSONFlag(os.Args[1:]), os.Stdout, os.Stderr, err.Error()))
	}
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func CheckDockerSocket(path string) error { return CheckContainerDockerSocket(path, true) }

func CheckContainerDockerSocket(path string, inside bool) error {
	if !inside {
		return nil
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("security perimeter violation: %s exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("security perimeter violation: %s (%v)", path, err)
	}
	return nil
}

func ParseCapEff(status string) (uint64, error) {
	for _, line := range strings.Split(status, "\n") {
		if k, v, ok := strings.Cut(line, "CapEff:"); ok && k == "" {
			return strconv.ParseUint(strings.TrimSpace(v), 16, 64)
		}
	}
	return 0, errors.New("CapEff missing")
}

func HasCapSetUID(capEff uint64) bool { return (capEff & 0xc0) == 0xc0 }

func runAskPass(fdStr string, args []string, stdout, stderr io.Writer) int {
	fd, err := strconv.Atoi(fdStr)
	if err != nil || fd < 3 {
		fmt.Fprintf(stderr, "error: invalid askpass file descriptor %q\n", fdStr)
		return 1
	}
	f := os.NewFile(uintptr(fd), "askpass-fd")
	if f == nil {
		fmt.Fprintf(stderr, "error: unable to open askpass file descriptor %d\n", fd)
		return 1
	}
	defer func() { _ = f.Close() }()
	if err := gitops.HandleAskPass(args, f, stdout); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	wantJSON := cli.HasJSONFlag(args)
	hostFlags, rest, err := hostproxy.ParseHostFlags(args, os.Getenv)
	if err != nil {
		return cli.Fail(wantJSON, stdout, stderr, secret.NewScrubber().Scrub(err.Error()))
	}
	wantJSON = cli.HasJSONFlag(rest)

	inside := insideContainerFn()
	if inside && hostFlags.ContainerExplicit {
		return cli.Fail(wantJSON, stdout, stderr, "--container cannot be used inside a container")
	}
	if len(rest) == 0 {
		return cli.Fail(wantJSON, stdout, stderr, "missing subcommand")
	}

	cmd := rest[0]
	cmdArgs := rest[1:]

	if cmd == "daemon" && hostFlags.ContainerExplicit {
		return cli.Fail(wantJSON, stdout, stderr, "daemon is local-only and cannot be used with --container")
	}

	if cmd == "upgrade" {
		if inside {
			return cli.Fail(wantJSON, stdout, stderr, "upgrade must be run on the host, not inside a container")
		}
		if hostFlags.LocalExplicit && hostFlags.Local {
			return cli.Fail(wantJSON, stdout, stderr, "upgrade cannot be used with --local")
		}
		return runUpgradeFn(cmdArgs, hostFlags.Container, version, stdout, stderr)
	}

	if !inside && !hostFlags.Local && hostproxy.ShouldProxy(cmd, cmdArgs) {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		proxy := &hostproxy.Proxy{}
		res, err := proxy.Exec(ctx, hostFlags.Container, cmd, cmdArgs, stdin, stdout, stderr)
		if err != nil {
			return cli.Fail(wantJSON, stdout, stderr, secret.NewScrubber().Scrub(err.Error()))
		}
		if wantJSON && res.ExitCode != 0 && res.StdoutBytes == 0 {
			msg := strings.TrimSpace(res.StderrTail)
			if msg == "" {
				msg = fmt.Sprintf("docker exec failed with exit code %d", res.ExitCode)
			}
			return cli.Fail(true, stdout, stderr, msg)
		}
		return res.ExitCode
	}

	switch cmd {
	case "--help", "-h", "help":
		_, _ = io.WriteString(stdout, usageText)
		return 0
	case "daemon":
		return cli.RunDaemon(cmdArgs, stdout, stderr)
	case "repo":
		return cli.RunRepo(cmdArgs, stdout, stderr)
	case "secret":
		return cli.RunSecret(cmdArgs, stdin, stdout, stderr)
	case "health":
		return cli.RunHealth(cmdArgs, stdout, stderr)
	case "check":
		return cli.RunCheck(cmdArgs, stdout, stderr)
	case "tick":
		return cli.RunTick(cmdArgs, stdout, stderr)
	case "status":
		return cli.RunStatus(cmdArgs, stdout, stderr)
	case "version":
		if err := cli.EnsureOnlyJSONFlag(cmdArgs); err != nil {
			return cli.Fail(wantJSON, stdout, stderr, err.Error())
		}
		if wantJSON {
			cli.WriteJSON(stdout, map[string]any{
				"ok":      true,
				"version": version,
			})
		} else {
			fmt.Fprintf(stdout, "auto-review %s\n", version)
		}
		return 0
	case "probe":
		return cli.RunProbe(cmdArgs, stdout, stderr)
	default:
		return cli.Fail(wantJSON, stdout, stderr, secret.NewScrubber().Scrub(fmt.Sprintf("unknown command: %s", cmd)))
	}
}
