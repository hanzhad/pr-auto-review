package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
)

func RunHealth(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		_, _ = io.WriteString(stdout, "Usage: auto-review health [flags]\n")
		return 0
	}
	_, bools, _, cfgPath, explicit, err := parseRepoCmd(args, []string{"--config"}, []string{"--json", "--vps-secrets"}, 0)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	cfg, mode, store, err := openStoreForCLI(cfgPath, explicit, bools["--vps-secrets"], true, stderr)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	var names []string
	for _, p := range cfg.Auth {
		for _, s := range []string{p.PrivateKeySecret, p.TokenSecret} {
			if s != "" && !slices.Contains(names, s) {
				names = append(names, s)
			}
		}
	}
	slices.Sort(names)
	statuses, err := store.Status(context.Background(), names)
	var b strings.Builder
	fmt.Fprintf(&b, "mode=%s runtime_dir=%s\n", mode, cfg.Secrets.RuntimeDir)
	for _, st := range statuses {
		fmt.Fprintf(&b, "%s\tsource=%s\treadiness=%s\n", st.Name, st.Source, st.Readiness)
	}
	return emitCLIResult(args, stdout, stderr, map[string]any{"ok": true, "mode": mode, "runtime_dir": cfg.Secrets.RuntimeDir, "secrets": statuses}, b.String(), store.Scrubber(), err)
}
