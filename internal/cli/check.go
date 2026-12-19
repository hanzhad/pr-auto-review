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

	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
	trackerfactory "github.com/hanzhad/pr-auto-review/internal/tracker/factory"
)

type checkResult struct {
	OK        bool                  `json:"ok"`
	Repo      string                `json:"repo"`
	PR        int                   `json:"pr"`
	HeadSHA   string                `json:"head_sha"`
	Reviewed  bool                  `json:"reviewed"`
	Verdict   string                `json:"verdict"`
	Findings  int                   `json:"findings"`
	Stale     bool                  `json:"stale"`
	ReviewSHA string                `json:"review_sha"`
	Briefing  *tracker.TaskBriefing `json:"briefing,omitempty"`
}

func RunCheck(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		_, _ = io.WriteString(stdout, "Usage: auto-review check <owner/repo> <pr> [--briefing] [--config <path>] [--vps-secrets] [--json]\n")
		return 0
	}
	_, bools, pos, cfgPath, explicit, err := parseRepoCmd(args, []string{"--config"}, []string{"--json", "--vps-secrets", "--briefing"}, 2)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	repo := pos[0]
	prNum, prErr := strconv.Atoi(pos[1])
	if _, _, repoErr := gitops.ValidateRepoSlug(repo); repoErr != nil || prErr != nil || prNum <= 0 {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, fmt.Errorf("invalid repo %q or PR %q", repo, pos[1]))
	}
	cfg, _, store, err := openStoreForCLI(cfgPath, explicit, bools["--vps-secrets"], true, stderr)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	sc := store.Scrubber()
	if !bools["--briefing"] && daemon.IsRunning(cfg.Secrets.RuntimeDir) {
		var res checkResult
		if err := callDaemon(cfg.Secrets.RuntimeDir, 30*time.Second, "check.run", map[string]any{"repo": repo, "pr": prNum}, &res); err != nil {
			return emitCLIResult(args, stdout, stderr, nil, "", sc, err)
		}
		code := 0
		if !res.Reviewed {
			code = 2
		} else if res.Verdict == string(model.VerdictFindings) {
			code = 3
		}
		return emitCheckResult(args, stdout, res, code)
	}
	forgeName, forgeAuth := cfg.Defaults.Forge, cfg.Defaults.ForgeAuth
	trackerName, trackerAuth := cfg.Defaults.Tracker, cfg.Defaults.TrackerAuth
	for _, r := range cfg.Repos {
		if strings.EqualFold(r.Repo, repo) {
			forgeName, forgeAuth = cmp.Or(r.Forge, forgeName), cmp.Or(r.ForgeAuth, forgeAuth)
			trackerName, trackerAuth = cmp.Or(r.Tracker, trackerName), cmp.Or(r.TrackerAuth, trackerAuth)
			break
		}
	}
	if trackerAuth == "" && trackerName == "github-issues" {
		trackerAuth = forgeAuth
	}
	if forgeName != "github" || forgeAuth == "" {
		return emitCLIResult(args, stdout, stderr, nil, "", sc, errors.New("no github forge_auth profile configured"))
	}
	fg, err := github.New(cfg.Auth[forgeAuth], store, nil)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var id model.Identity
		var prObj model.PullRequest
		var reviews []model.Review
		if id, err = fg.WhoAmI(ctx); err == nil {
			if prObj, err = fg.GetPR(ctx, repo, prNum); err == nil {
				if reviews, err = fg.ListReviews(ctx, repo, prNum); err == nil {
					res, code := evaluateCheck(repo, prObj, id.Login, reviews)
					if bools["--briefing"] {
						if trackerAuth == "" {
							return emitCLIResult(args, stdout, stderr, nil, "", sc, fmt.Errorf("unsupported or unconfigured tracker %q", trackerName))
						}
						var tr tracker.Tracker
						if tr, err = trackerfactory.New(trackerName, cfg.Auth[trackerAuth], store, nil); err == nil {
							var b tracker.TaskBriefing
							if b, err = tr.ResolveIssues(ctx, tracker.TrackerRequest{
								Repo: repo, PR: prNum, Title: prObj.Title, Body: prObj.Body, HeadRef: prObj.HeadRef,
							}); err == nil {
								res.Briefing = &b
							}
						}
						if err != nil {
							return emitCLIResult(args, stdout, stderr, nil, "", sc, err)
						}
					}
					return emitCheckResult(args, stdout, res, code)
				}
			}
		}
	}
	return emitCLIResult(args, stdout, stderr, nil, "", sc, err)
}

func emitCheckResult(args []string, stdout io.Writer, res checkResult, code int) int {
	if HasJSONFlag(args) {
		WriteJSON(stdout, res)
	} else {
		fmt.Fprintf(stdout, "repo=%s pr=%d head=%s reviewed=%v verdict=%s findings=%d stale=%v review_sha=%s\n",
			res.Repo, res.PR, res.HeadSHA, res.Reviewed, res.Verdict, res.Findings, res.Stale, res.ReviewSHA)
		if res.Briefing != nil && res.Briefing.Markdown != "" {
			fmt.Fprintf(stdout, "\n%s\n", res.Briefing.Markdown)
		}
	}
	return code
}

func evaluateCheck(repo string, pr model.PullRequest, login string, reviews []model.Review) (checkResult, int) {
	res, staleSHA := checkResult{OK: true, Repo: repo, PR: pr.Number, HeadSHA: pr.HeadSHA}, ""
	for i := len(reviews) - 1; i >= 0; i-- {
		rv := reviews[i]
		if !strings.EqualFold(rv.Author, login) || strings.EqualFold(rv.State, "DISMISSED") {
			continue
		}
		sha, verdict, findings := rv.CommitID, "clean", 0
		if mark, err := prompt.ParseMachineMark(rv.Body); err == nil {
			if mark.Verdict == string(model.VerdictMalformed) || (rv.CommitID != "" && mark.SHA != "" && mark.SHA != rv.CommitID) {
				continue
			}
			sha, verdict, findings = cmp.Or(rv.CommitID, mark.SHA), mark.Verdict, mark.Findings
		} else if !prompt.IsAutomatedReview(rv.Body) {
			continue
		} else if strings.EqualFold(rv.State, "REQUEST_CHANGES") || strings.EqualFold(rv.State, "CHANGES_REQUESTED") {
			verdict = "findings"
		}
		if sha == pr.HeadSHA && sha != "" {
			res.Reviewed, res.Verdict, res.Findings, res.ReviewSHA = true, verdict, findings, pr.HeadSHA
			if verdict == string(model.VerdictFindings) {
				return res, 3
			}
			return res, 0
		}
		if sha != "" && staleSHA == "" {
			staleSHA = sha
		}
	}
	if staleSHA != "" {
		res.Stale, res.ReviewSHA = true, staleSHA
	}
	return res, 2
}
