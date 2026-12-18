package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
	trackerfactory "github.com/hanzhad/pr-auto-review/internal/tracker/factory"
)

type forgeHealth struct {
	Profile string `json:"profile"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
	Login   string `json:"login"`
	Error   string `json:"error"`
}

type trackerHealth struct {
	Profile string `json:"profile"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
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

	type trackerTarget struct{ profile, kind string }
	var trackerTargets []trackerTarget
	seenTracker := map[string]bool{}
	addTracker := func(kind, profName string) {
		if (kind == "github-issues" || kind == "linear") && profName != "" && !seenTracker[profName+":"+kind] {
			seenTracker[profName+":"+kind] = true
			trackerTargets = append(trackerTargets, trackerTarget{profile: profName, kind: kind})
		}
	}
	if len(cfg.Repos) == 0 {
		tAuth := cfg.Defaults.TrackerAuth
		if tAuth == "" && cfg.Defaults.Tracker == "github-issues" {
			tAuth = cfg.Defaults.ForgeAuth
		}
		addTracker(cfg.Defaults.Tracker, tAuth)
	} else {
		if cfg.Defaults.TrackerAuth != "" {
			addTracker(cfg.Defaults.Tracker, cfg.Defaults.TrackerAuth)
		}
		for _, r := range cfg.Repos {
			tKind := cmp.Or(r.Tracker, cfg.Defaults.Tracker)
			tAuth := cmp.Or(r.TrackerAuth, cfg.Defaults.TrackerAuth)
			if tAuth == "" && tKind == "github-issues" {
				tAuth = cmp.Or(r.ForgeAuth, cfg.Defaults.ForgeAuth)
			}
			addTracker(tKind, tAuth)
		}
	}
	slices.SortFunc(trackerTargets, func(a, b trackerTarget) int {
		return cmp.Compare(a.profile, b.profile)
	})
	trackers := make([]trackerHealth, 0, len(trackerTargets))
	for _, tgt := range trackerTargets {
		th := trackerHealth{Profile: tgt.profile, Kind: tgt.kind}
		var tr tracker.Tracker
		var tErr error
		tr, tErr = trackerfactory.New(tgt.kind, cfg.Auth[tgt.profile], store, nil)
		if tErr == nil {
			tCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			tErr = tr.Health(tCtx)
			cancel()
		}
		if th.OK = tErr == nil; !th.OK {
			th.Error = sc.Scrub(tErr.Error())
		}
		trackers = append(trackers, th)
		fmt.Fprintf(&b, "tracker=%s\tkind=%s\tok=%v\terror=%s\n", th.Profile, th.Kind, th.OK, th.Error)
	}

	return emitCLIResult(args, stdout, stderr, map[string]any{"ok": true, "mode": mode, "runtime_dir": cfg.Secrets.RuntimeDir, "secrets": statuses, "forges": forges, "trackers": trackers}, b.String(), sc, err)
}
