package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/hanzhad/pr-auto-review/internal/scan"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("repo-scan", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	tree := fs.String("tree", "", "scan a file or directory tree")
	history := fs.Bool("history", false, "scan git commit history")
	revRange := fs.String("range", "", "git revision range for --history")
	denyFile := fs.String("deny-file", "", "path to optional private deny list")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "unexpected positional arguments")
		return 2
	}
	if (*tree != "") == *history {
		fmt.Fprintln(os.Stderr, "give exactly one of --tree and --history")
		return 2
	}
	if *revRange != "" && !*history {
		fmt.Fprintln(os.Stderr, "--range goes with --history")
		return 2
	}

	var deny []scan.DenyTerm
	denyPath := *denyFile
	if denyPath == "" {
		denyPath = os.Getenv("SCAN_DENY_FILE")
	}
	if denyPath != "" {
		loaded, err := scan.LoadDeny(denyPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "cannot read the deny file")
			return 2
		}
		deny = loaded
	}

	var (
		findings []string
		err      error
	)
	if *tree != "" {
		findings, err = scan.ScanTree(*tree, deny)
	} else {
		revArgs := []string{"--all"}
		if *revRange != "" {
			revArgs = []string{*revRange}
		}
		findings, err = scan.ScanHistory(".", revArgs, deny)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "scan failed: %v\n", err)
		return 2
	}

	for _, f := range findings {
		fmt.Println(f)
	}
	fmt.Printf("findings: %d\n", len(findings))
	if len(findings) > 0 {
		return 1
	}
	return 0
}
