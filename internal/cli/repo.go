package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

type repoView struct {
	Repo         string `json:"repo"`
	Paused       bool   `json:"paused"`
	PausedReason string `json:"paused_reason,omitempty"`
	Model        string `json:"model,omitempty"`
}

func RunRepo(args []string, stdout, stderr io.Writer) int {
	wantJSON := slices.Contains(args, "--json")
	if len(args) == 0 || (strings.HasPrefix(args[0], "-") && args[0] != "--help" && args[0] != "-h") {
		return failRepo(wantJSON, stdout, stderr, "missing repo subcommand")
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		_, _ = io.WriteString(stdout, "Usage: auto-review repo <add|pause|resume|list> [flags]\n")
		return 0
	}
	if err := dispatchRepo(args[0], args[1:], wantJSON, stdout); err != nil {
		return failRepo(wantJSON, stdout, stderr, err.Error())
	}
	return 0
}

func dispatchRepo(sub string, args []string, wantJSON bool, stdout io.Writer) error {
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
		return fmt.Errorf("unknown repo subcommand: %s", sub)
	}
	vals, bools, pos, cfgPath, explicit, err := parseRepoCmd(args, valFlags, boolFlags, wantPos)
	if err != nil {
		return err
	}
	if sub == "list" {
		repos, err := config.RepoList(cfgPath, explicit)
		if err != nil {
			return err
		}
		if wantJSON {
			views := make([]repoView, 0, len(repos))
			for _, r := range repos {
				views = append(views, repoView{Repo: r.Repo, Paused: r.Paused, PausedReason: r.PausedReason, Model: r.Model})
			}
			return json.NewEncoder(stdout).Encode(map[string]any{"ok": true, "config": cfgPath, "repos": views})
		}
		for _, r := range repos {
			fmt.Fprintf(stdout, "%s\tpaused=%v\t%s\n", r.Repo, r.Paused, r.PausedReason)
		}
		return nil
	}
	var cfg model.Config
	if sub == "add" {
		rc := model.RepoConfig{
			Repo: pos[0], Forge: vals["--forge"], ForgeAuth: vals["--forge-auth"],
			Tracker: vals["--tracker"], TrackerAuth: vals["--tracker-auth"],
			Harness: vals["--harness"], HarnessAuth: vals["--harness-auth"], Model: vals["--model"],
		}
		for dst, flag := range map[**bool]string{&rc.ReviewAll: "--all", &rc.SelfReview: "--self-review", &rc.SkipBots: "--skip-bots"} {
			if bools[flag] {
				v := true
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
		return err
	}
	var found model.RepoConfig
	for _, r := range cfg.Repos {
		if strings.EqualFold(r.Repo, pos[0]) {
			found = r
			break
		}
	}
	if wantJSON {
		return json.NewEncoder(stdout).Encode(map[string]any{
			"ok": true, "config": cfgPath,
			"repo": repoView{Repo: found.Repo, Paused: found.Paused, PausedReason: found.PausedReason, Model: found.Model},
		})
	}
	_, err = fmt.Fprintf(stdout, "%sd %s\n", sub, found.Repo)
	return err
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
		switch {
		case slices.Contains(boolFlags, name):
			if hasEq && eqVal != "true" && eqVal != "false" {
				return nil, nil, nil, "", false, fmt.Errorf("invalid boolean for %s: %q", name, eqVal)
			}
			bools[name] = !hasEq || eqVal == "true"
		case slices.Contains(valueFlags, name):
			if hasEq {
				vals[name] = eqVal
			} else if i+1 >= len(args) {
				return nil, nil, nil, "", false, fmt.Errorf("flag %s requires a value", name)
			} else {
				i++
				vals[name] = args[i]
			}
		default:
			return nil, nil, nil, "", false, fmt.Errorf("unknown flag: %s", name)
		}
	}
	if len(pos) != wantPos {
		return nil, nil, nil, "", false, fmt.Errorf("expected %d positional argument(s), got %d", wantPos, len(pos))
	}
	cfgPath, explicit, err := config.ResolvePath(vals["--config"])
	return vals, bools, pos, cfgPath, explicit, err
}

func failRepo(wantJSON bool, stdout, stderr io.Writer, msg string) int {
	if wantJSON {
		_ = json.NewEncoder(stdout).Encode(map[string]any{"ok": false, "error": msg})
	} else {
		fmt.Fprintf(stderr, "error: %s\n", msg)
	}
	return 1
}
