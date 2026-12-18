package main

import (
	"fmt"
	"io"
	"os"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

var version = "2.0.0-dev"

const usageText = `auto-review - sandboxed pull request auto-reviewer

Usage:
  auto-review <command> [flags]

Commands:
  repo      Manage configured repositories (add, pause, resume, list)
  secret    Store write-only secrets (set, import)
  health    Check runtime directory and secret readiness
  version   Print binary version
  probe     Verify embedded prompts and sandbox profile
  help      Show this help text

Flags:
  --json    Emit machine-readable JSON output
  --help    Show this help text
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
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
	case "repo":
		return cli.RunRepo(rest, stdout, stderr)
	case "secret":
		return cli.RunSecret(rest, os.Stdin, stdout, stderr)
	case "health":
		return cli.RunHealth(rest, stdout, stderr)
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
