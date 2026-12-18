package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

type forgeHealth struct {
	Profile string `json:"profile"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
	Login   string `json:"login"`
	Error   string `json:"error"`
}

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
	var names, forgeNames []string
	for name, p := range cfg.Auth {
		for _, s := range []string{p.PrivateKeySecret, p.TokenSecret} {
			if s != "" && !slices.Contains(names, s) {
				names = append(names, s)
			}
		}
		if p.Kind == "github-pat" || p.Kind == "github-app" {
			forgeNames = append(forgeNames, name)
		}
	}
	slices.Sort(names)
	slices.Sort(forgeNames)
	statuses, err := store.Status(context.Background(), names)
	var b strings.Builder
	fmt.Fprintf(&b, "mode=%s runtime_dir=%s\n", mode, cfg.Secrets.RuntimeDir)
	for _, st := range statuses {
		fmt.Fprintf(&b, "%s\tsource=%s\treadiness=%s\n", st.Name, st.Source, st.Readiness)
	}
	forges, sc := make([]forgeHealth, 0, len(forgeNames)), store.Scrubber()
	for _, name := range forgeNames {
		prof := cfg.Auth[name]
		fh := forgeHealth{Profile: name, Kind: prof.Kind}
		fg, pErr := github.New(prof, store, nil)
		if pErr == nil {
			pCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var id model.Identity
			if pErr = fg.Health(pCtx, ""); pErr == nil {
				if id, pErr = fg.WhoAmI(pCtx); pErr == nil {
					fh.Login = id.Login
				}
			}
			cancel()
		}
		if fh.OK = pErr == nil; !fh.OK {
			fh.Error = sc.Scrub(pErr.Error())
		}
		forges = append(forges, fh)
		fmt.Fprintf(&b, "forge=%s\tkind=%s\tok=%v\tlogin=%s\terror=%s\n", fh.Profile, fh.Kind, fh.OK, fh.Login, fh.Error)
	}
	return emitCLIResult(args, stdout, stderr, map[string]any{"ok": true, "mode": mode, "runtime_dir": cfg.Secrets.RuntimeDir, "secrets": statuses, "forges": forges}, b.String(), sc, err)
}
