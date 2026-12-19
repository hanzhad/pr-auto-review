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
	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/mcp"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

var version = "2.0.0-dev"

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
  mcp       Run built-in stdio JSON-RPC 2.0 MCP server
  version   Print binary version
  probe     Verify embedded prompts, sandbox profile, and git ops
  help      Show this help text

Flags:
  --json    Emit machine-readable JSON output
  --help    Show this help text
`

func main() {
	if fdStr := os.Getenv("AUTO_REVIEW_ASKPASS_FD"); fdStr != "" {
		os.Exit(runAskPass(fdStr, os.Args[1:], os.Stdout, os.Stderr))
	}
	if err := CheckContainerDockerSocket(filepath.Join("/var", "run", "docker.sock"), insideContainer()); err != nil {
		os.Exit(cli.Fail(cli.HasJSONFlag(os.Args[1:]), os.Stdout, os.Stderr, err.Error()))
	}
	if err := dropContainerPrivileges(); err != nil {
		os.Exit(cli.Fail(cli.HasJSONFlag(os.Args[1:]), os.Stdout, os.Stderr, err.Error()))
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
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

func run(args []string, stdout, stderr io.Writer) int {
	wantJSON := cli.HasJSONFlag(args)
	if len(args) == 0 {
		return cli.Fail(wantJSON, stdout, stderr, "missing subcommand")
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "--help", "-h", "help":
		_, _ = io.WriteString(stdout, usageText)
		return 0
	case "daemon":
		return cli.RunDaemon(rest, stdout, stderr)
	case "repo":
		return cli.RunRepo(rest, stdout, stderr)
	case "secret":
		return cli.RunSecret(rest, os.Stdin, stdout, stderr)
	case "health":
		return cli.RunHealth(rest, stdout, stderr)
	case "check":
		return cli.RunCheck(rest, stdout, stderr)
	case "tick":
		return cli.RunTick(rest, stdout, stderr)
	case "status":
		return cli.RunStatus(rest, stdout, stderr)
	case "mcp":
		return runMCP(rest, os.Stdin, stdout, stderr)
	case "version":
		if err := cli.EnsureOnlyJSONFlag(rest); err != nil {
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
		return cli.RunProbe(rest, stdout, stderr)
	default:
		return cli.Fail(wantJSON, stdout, stderr, secret.NewScrubber().Scrub(fmt.Sprintf("unknown command: %s", cmd)))
	}
}

func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		_, _ = io.WriteString(stdout, "Usage: auto-review mcp [--config <path>] [--runtime-dir <dir>] [--vps-secrets]\n")
		return 0
	}
	var cfgFlag, rtFlag string
	var vpsFlag bool
	for i := 0; i < len(args); i++ {
		name, val, hasEq := strings.Cut(args[i], "=")
		if (name == "--config" || name == "--runtime-dir") && !hasEq && i+1 < len(args) {
			i, val, hasEq = i+1, args[i+1], true
		}
		if name == "--config" && hasEq {
			cfgFlag = val
		} else if name == "--runtime-dir" && hasEq {
			rtFlag = val
		} else if name == "--vps-secrets" && (!hasEq || val == "true" || val == "false") {
			vpsFlag = !hasEq || val == "true"
		} else {
			fmt.Fprintf(stderr, "error: invalid mcp argument %s\n", args[i])
			return 1
		}
	}
	cfgPath, explicit, err := config.ResolvePath(cfgFlag)
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = mcp.New(mcp.Options{Stdin: stdin, Stdout: stdout, Stderr: stderr, ConfigPath: cfgPath, ConfigExplicit: explicit, RuntimeDir: rtFlag, VPSMode: vpsFlag, Version: version}).Serve(ctx)
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: %s\n", secret.NewScrubber().Scrub(err.Error()))
		return 1
	}
	return 0
}
