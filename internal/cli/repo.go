package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type repoView struct {
	Repo         string `json:"repo"`
	Paused       bool   `json:"paused"`
	PausedReason string `json:"paused_reason,omitempty"`
	Model        string `json:"model,omitempty"`
}

func RunRepo(args []string, stdout, stderr io.Writer) int {
	wantJSON := HasJSONFlag(args)
	payload, text, err := runRepoSub(args)
	if err != nil {
		return Fail(wantJSON, stdout, stderr, secret.NewScrubber().Scrub(err.Error()))
	}
	if payload == nil || !wantJSON {
		_, _ = io.WriteString(stdout, text)
	} else {
		WriteJSON(stdout, payload)
	}
	return 0
}

func runRepoSub(args []string) (map[string]any, string, error) {
	if len(args) == 0 || (strings.HasPrefix(args[0], "-") && args[0] != "--help" && args[0] != "-h") {
		return nil, "", fmt.Errorf("missing repo subcommand")
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" || sub == "help" {
		return nil, "Usage: auto-review repo <add|pause|resume|list> [flags]\n", nil
	}
	valFlags, boolFlags, wantPos := []string{"--config"}, []string{"--json"}, 1
	switch sub {
	case "add":
		valFlags = append(valFlags, "--model", "--forge", "--forge-auth", "--tracker", "--tracker-auth", "--harness", "--harness-auth")
		boolFlags = append(boolFlags, "--all", "--self-review", "--skip-bots", "--update", "--no-verify")
	case "pause":
		valFlags = append(valFlags, "--reason")
	case "resume":
	case "list":
		wantPos = 0
	default:
		return nil, "", fmt.Errorf("unknown repo subcommand: %s", sub)
	}
	vals, bools, pos, cfgPath, explicit, err := parseRepoCmd(args[1:], valFlags, boolFlags, wantPos)
	if err != nil {
		return nil, "", err
	}
	if sub == "list" {
		repos, err := config.RepoList(cfgPath, explicit)
		if err != nil {
			return nil, "", err
		}
		views := make([]repoView, 0, len(repos))
		var b strings.Builder
		for _, r := range repos {
			views = append(views, repoView{Repo: r.Repo, Paused: r.Paused, PausedReason: r.PausedReason, Model: r.Model})
			fmt.Fprintf(&b, "%s\tpaused=%v\t%s\n", r.Repo, r.Paused, r.PausedReason)
		}
		return map[string]any{"ok": true, "config": cfgPath, "repos": views}, b.String(), nil
	}
	var cfg model.Config
	if sub == "add" {
		if !bools["--no-verify"] {
			if cfg, cErr := config.LoadOrDefault(cfgPath, explicit); cErr == nil && daemon.IsRunning(cfg.Secrets.RuntimeDir) {
				if err := callDaemon(cfg.Secrets.RuntimeDir, 30*time.Second, "repo.verify", map[string]any{
					"repo": pos[0], "forge": vals["--forge"], "forge_auth": vals["--forge-auth"],
				}, nil); err != nil {
					return nil, "", errors.New(secret.NewScrubber().Scrub(err.Error()))
				}
			} else if err := verifyRepoGitOps(pos[0]); err != nil {
				return nil, "", err
			}
		}
		rc := model.RepoConfig{
			Repo: pos[0], Forge: vals["--forge"], ForgeAuth: vals["--forge-auth"],
			Tracker: vals["--tracker"], TrackerAuth: vals["--tracker-auth"],
			Harness: vals["--harness"], HarnessAuth: vals["--harness-auth"], Model: vals["--model"],
		}
		for dst, flag := range map[**bool]string{&rc.ReviewAll: "--all", &rc.SelfReview: "--self-review", &rc.SkipBots: "--skip-bots"} {
			if v, ok := bools[flag]; ok {
				*dst = &v
			}
		}
		cfg, err = config.RepoAdd(cfgPath, rc, bools["--update"])
	} else if sub == "pause" {
		cfg, err = config.RepoPause(cfgPath, pos[0], vals["--reason"])
	} else {
		cfg, err = config.RepoResume(cfgPath, pos[0])
	}
	if err != nil {
		return nil, "", err
	}
	var found model.RepoConfig
	for _, r := range cfg.Repos {
		if strings.EqualFold(r.Repo, pos[0]) {
			found = r
			break
		}
	}
	return map[string]any{
		"ok": true, "config": cfgPath,
		"repo": repoView{Repo: found.Repo, Paused: found.Paused, PausedReason: found.PausedReason, Model: found.Model},
	}, fmt.Sprintf("%sd %s\n", sub, found.Repo), nil
}

func verifyRepoGitOps(slug string) error {
	owner, name, err := gitops.ValidateRepoSlug(slug)
	if err != nil {
		return err
	}
	cloneRoot, err := gitops.EnsureCloneRoot("")
	if err != nil {
		return err
	}
	repoDir := filepath.Join(cloneRoot, owner, name)
	_, err = os.Lstat(repoDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := gitops.ScrubCredentials(repoDir); err != nil {
		return err
	}
	return gitops.WorktreePrune(context.Background(), repoDir)
}

func parseRepoCmd(args, valueFlags, boolFlags []string, wantPos int) (map[string]string, map[string]bool, []string, string, bool, error) {
	vals, bools := map[string]string{}, map[string]bool{}
	var pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			pos = append(pos, arg)
			continue
		}
		name, eqVal, hasEq := strings.Cut(arg, "=")
		if slices.Contains(boolFlags, name) {
			if hasEq && eqVal != "true" && eqVal != "false" {
				return nil, nil, nil, "", false, fmt.Errorf("invalid boolean for %s: %q", name, eqVal)
			}
			bools[name] = !hasEq || eqVal == "true"
		} else if slices.Contains(valueFlags, name) {
			if !hasEq {
				if i+1 >= len(args) {
					return nil, nil, nil, "", false, fmt.Errorf("flag %s requires a value", name)
				}
				i++
				eqVal = args[i]
			}
			vals[name] = eqVal
		} else {
			return nil, nil, nil, "", false, fmt.Errorf("unknown flag: %s", name)
		}
	}
	if len(pos) != wantPos {
		return nil, nil, nil, "", false, fmt.Errorf("expected %d positional argument(s), got %d", wantPos, len(pos))
	}
	cfgPath, explicit, err := config.ResolvePath(vals["--config"])
	return vals, bools, pos, cfgPath, explicit, err
}
