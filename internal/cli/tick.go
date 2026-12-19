package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/factory"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
	trackerfactory "github.com/hanzhad/pr-auto-review/internal/tracker/factory"
)

func RunTick(args []string, stdout, stderr io.Writer) int {
	return RunTickWith(args, stdout, stderr, ContainerCapOptions{})
}

func RunTickWith(args []string, stdout, stderr io.Writer, caps ContainerCapOptions) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		_, _ = io.WriteString(stdout, "Usage: auto-review tick [<owner/repo>] [--pr <N> [--dry-run]] [--config <path>] [--vps-secrets] [--json]\n")
		return 0
	}
	vals, bools, pos, err := map[string]string{}, map[string]bool{}, []string{}, error(nil)
	for i := 0; i < len(args) && err == nil; i++ {
		if !strings.HasPrefix(args[i], "-") || args[i] == "-" {
			pos = append(pos, args[i])
		} else if name, eq, hasEq := strings.Cut(args[i], "="); name == "--json" || name == "--vps-secrets" || name == "--dry-run" {
			bools[name] = !hasEq || eq == "true"
			if hasEq && eq != "true" && eq != "false" {
				err = fmt.Errorf("invalid bool %s", name)
			}
		} else if name == "--config" || name == "--pr" {
			if !hasEq && i+1 < len(args) {
				i, eq, hasEq = i+1, args[i+1], true
			}
			vals[name] = eq
			if !hasEq {
				err = fmt.Errorf("missing value for %s", name)
			}
		} else {
			err = fmt.Errorf("unknown flag: %s", name)
		}
	}
	prNum, prErr := strconv.Atoi(vals["--pr"])
	if err == nil && ((vals["--pr"] == "" && (len(pos) > 0 || bools["--dry-run"])) || (vals["--pr"] != "" && (len(pos) > 1 || prErr != nil || prNum <= 0))) {
		err = fmt.Errorf("invalid tick args (pr=%q)", vals["--pr"])
	}
	cfgPath, explicit, rErr := config.ResolvePath(vals["--config"])
	if err = cmp.Or(err, rErr); err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	cfg, _, store, err := openStoreForCLI(cfgPath, explicit, bools["--vps-secrets"], true, stderr)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	sc := store.Scrubber()
	if vals["--pr"] == "" {
		var snap model.StatusSnapshot
		var lErr error
		if daemon.IsRunning(cfg.Secrets.RuntimeDir) {
			lErr = callDaemon(cfg.Secrets.RuntimeDir, 20*time.Minute, "tick.run", nil, &snap)
		} else if caps.missingSetUID() {
			lErr = errors.New("tick inside container without CAP_SETUID requires a running daemon (start 'auto-review daemon' or grant CAP_SETUID)")
		} else {
			var lock io.Closer
			if lock, lErr = scheduler.AcquireDaemonLock(cfg.Secrets.RuntimeDir); lErr == nil {
				defer func() { _ = lock.Close() }()
				snap, lErr = scheduler.New(scheduler.Options{Store: store}).Tick(context.Background(), cfg)
			}
		}
		return emitCLIResult(args, stdout, stderr, map[string]any{"ok": true, "phase": snap.Phase, "queued": len(snap.Queued), "reviewed": len(snap.RecentResults), "errors": len(snap.TickErrors)}, fmt.Sprintf("tick complete results=%d errors=%d queued=%d\n", len(snap.RecentResults), len(snap.TickErrors), len(snap.Queued)), sc, lErr)
	}
	if !bools["--dry-run"] && caps.missingSetUID() {
		return emitCLIResult(args, stdout, stderr, nil, "", sc, errors.New("tick inside container without CAP_SETUID requires a running daemon (start 'auto-review daemon' or grant CAP_SETUID)"))
	}
	repo := ""
	if len(pos) == 1 {
		repo = pos[0]
		_, _, err = gitops.ValidateRepoSlug(repo)
	} else if len(cfg.Repos) == 1 {
		repo = cfg.Repos[0].Repo
	} else {
		err = fmt.Errorf("expected <owner/repo> when config has %d repos", len(cfg.Repos))
	}
	fName, fAuth, tName, tAuth := cfg.Defaults.Forge, cfg.Defaults.ForgeAuth, cfg.Defaults.Tracker, cfg.Defaults.TrackerAuth
	hName, hAuth := cfg.Defaults.Harness, cfg.Defaults.HarnessAuth
	for _, r := range cfg.Repos {
		if strings.EqualFold(r.Repo, repo) {
			fName, fAuth, tName, tAuth = cmp.Or(r.Forge, fName), cmp.Or(r.ForgeAuth, fAuth), cmp.Or(r.Tracker, tName), cmp.Or(r.TrackerAuth, tAuth)
			hName, hAuth = cmp.Or(r.Harness, hName), cmp.Or(r.HarnessAuth, hAuth)
			break
		}
	}
	if tAuth == "" && tName == "github-issues" {
		tAuth = fAuth
	}
	if err == nil && (fName != "github" || fAuth == "") {
		err = errors.New("no github forge_auth")
	}
	var tr tracker.Tracker
	var prep review.PreparedReview
	var runRes review.RunResult
	if fg, fgErr := github.New(cfg.Auth[fAuth], store, nil); cmp.Or(err, fgErr) == nil {
		if tAuth != "" {
			tr, err = trackerfactory.New(tName, cfg.Auth[tAuth], store, nil)
		}
		if err == nil && bools["--dry-run"] {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			prep, err = review.Prepare(ctx, review.PrepareRequest{Repo: repo, PR: prNum, Config: cfg, Forge: fg, Tracker: tr})
		} else if err == nil {
			hProf := model.AuthProfile{Kind: hName}
			if hAuth != "" {
				hProf = cfg.Auth[hAuth]
			}
			var hr harness.Harness
			if hr, err = factory.New(hProf, store, ""); err == nil {
				runRes, err = review.Run(context.Background(), review.RunRequest{
					Repo: repo, PR: prNum, Config: cfg, Store: store, Forge: fg, Tracker: tr, Harness: hr,
				})
			}
		}
	} else {
		err = cmp.Or(err, fgErr)
	}
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", sc, err)
	}
	if !bools["--dry-run"] {
		return emitCLIResult(args, stdout, stderr, map[string]any{
			"ok": true, "repo": repo, "pr": prNum, "dry_run": false, "head_sha": runRes.HeadSHA,
			"model": runRes.Model, "verdict": string(runRes.Verdict.Kind), "findings": runRes.Verdict.Findings,
			"event_posted": runRes.EventPosted, "check_run_posted": runRes.CheckRunPosted,
		}, fmt.Sprintf("repo=%s pr=%d dry_run=false head=%s model=%s verdict=%s findings=%d event=%s check_run=%v\n",
			repo, prNum, runRes.HeadSHA, runRes.Model, runRes.Verdict.Kind, runRes.Verdict.Findings, runRes.EventPosted, runRes.CheckRunPosted), sc, nil)
	}
	defer func() { _ = prep.Cleanup() }()
	toS := int(prep.Timeout / time.Second)
	return emitCLIResult(args, stdout, stderr, map[string]any{
		"ok": true, "repo": repo, "pr": prNum, "dry_run": true, "head_sha": prep.PR.HeadSHA,
		"model": prep.Model, "lines": prep.PatchLines, "files": len(prep.Files),
		"reading_plan": prep.ReadingPlan, "over_budget": prep.OverBudget, "timeout_s": toS,
	}, fmt.Sprintf("repo=%s pr=%d dry_run=true head=%s model=%s lines=%d files=%d timeout_s=%d\n",
		repo, prNum, prep.PR.HeadSHA, prep.Model, prep.PatchLines, len(prep.Files), toS), sc, nil)
}
