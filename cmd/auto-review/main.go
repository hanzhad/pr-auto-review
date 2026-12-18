package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/hanzhad/pr-auto-review/internal/cli"
)

var version = "2.0.0-dev"

const usageText = `auto-review - sandboxed pull request auto-reviewer

Usage:
  auto-review <command> [flags]

Commands:
  repo      Manage configured repositories (add, pause, resume, list)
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
	wantJSON := hasJSONFlag(args)
	if len(args) == 0 {
		return fail(wantJSON, stdout, stderr, "missing subcommand")
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "--help", "-h", "help":
		_, _ = io.WriteString(stdout, usageText)
		return 0
	case "repo":
		return cli.RunRepo(rest, stdout, stderr)
	case "version":
		if err := ensureOnlyJSONFlag(rest); err != nil {
			return fail(wantJSON, stdout, stderr, err.Error())
		}
		if wantJSON {
			writeJSON(stdout, map[string]any{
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
		return fail(wantJSON, stdout, stderr, fmt.Sprintf("unknown command: %s", cmd))
	}
}

func hasJSONFlag(args []string) bool {
	res := false
	for _, arg := range args {
		switch arg {
		case "--":
			return res
		case "--json", "--json=true":
			res = true
		case "--json=false":
			res = false
		}
	}
	return res
}

func ensureOnlyJSONFlag(args []string) error {
	for _, arg := range args {
		if arg != "--json" && arg != "--json=true" && arg != "--json=false" {
			return fmt.Errorf("unexpected argument: %s", arg)
		}
	}
	return nil
}

func fail(wantJSON bool, stdout, stderr io.Writer, msg string) int {
	if wantJSON {
		writeJSON(stdout, map[string]any{
			"ok":    false,
			"error": msg,
		})
	} else {
		fmt.Fprintf(stderr, "error: %s\n", msg)
	}
	return 1
}

func writeJSON(w io.Writer, payload any) {
	enc := json.NewEncoder(w)
	_ = enc.Encode(payload)
}
