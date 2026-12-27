package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/diff"
	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
)

type PrepareRequest struct {
	Repo, CloneRoot, RemoteURL string
	ModelOverride              string
	PR                         int
	ReReview                   bool
	Config                     model.Config
	Forge                      forge.Forge
	Tracker                    tracker.Tracker
}

type PreparedReview struct {
	Repo, RepoDir, WorktreeDir, Model, DiffPatch, Metadata, History, Guidance, Task string
	PR                                                                              model.PullRequest
	Timeout                                                                         time.Duration
	ReadingPlan, OverBudget                                                         bool
	CloseTokens, PatchLines                                                         int
	DroppedGenerated                                                                []diff.GeneratedFile
	Files                                                                           []diff.FileEntry
	Briefing                                                                        tracker.TaskBriefing
	Cleanup                                                                         func() error
}

func Prepare(ctx context.Context, req PrepareRequest) (PreparedReview, error) {
	if _, _, err := gitops.ValidateRepoSlug(req.Repo); err != nil || req.PR <= 0 || req.Forge == nil {
		return PreparedReview{}, cmp.Or(err, errors.New("invalid prepare request"))
	}
	ctx = forge.WithRepo(ctx, req.Repo)
	tok, wtBase, repoDir, ok := "", "", "", false
	scrub := func(err error) (PreparedReview, error) {
		sc := secret.NewScrubber()
		sc.Add([]byte(tok))
		return PreparedReview{}, errors.New(sc.Scrub(err.Error()))
	}
	prObj, err := req.Forge.GetPR(ctx, req.Repo, req.PR)
	if err == nil {
		if tok, err = req.Forge.GitToken(ctx); err == nil {
			if repoDir, err = gitops.Clone(ctx, gitops.CloneOptions{CloneRoot: req.CloneRoot, Repo: req.Repo, RemoteURL: req.RemoteURL, Token: tok}); err == nil {
				if err = gitops.FetchPR(ctx, gitops.FetchPROptions{RepoDir: repoDir, PR: req.PR, BaseRef: prObj.BaseRef, Token: tok}); err == nil {
					var wtRoot string
					if wtRoot, err = gitops.EnsureWorktreeRoot(filepath.Dir(filepath.Dir(repoDir))); err == nil {
						wtBase, err = os.MkdirTemp(wtRoot, fmt.Sprintf("auto-review-wt-%d-*", req.PR))
					}
				}
			}
		}
	}
	if err != nil {
		return scrub(err)
	}
	wtDir, once, cleanErr := filepath.Join(wtBase, "wt"), sync.Once{}, error(nil)
	cleanup := func() error {
		once.Do(func() {
			cleanErr = gitops.WorktreeRemove(context.Background(), repoDir, wtDir)
			_ = os.RemoveAll(wtBase)
		})
		return cleanErr
	}
	defer func() {
		if !ok {
			_ = cleanup()
		}
	}()
	rawPatch, genPaths := "", []string(nil)
	if _, err = gitops.WorktreeAdd(ctx, gitops.WorktreeAddOptions{RepoDir: repoDir, WorktreeDir: wtDir, PR: req.PR, ExpectedHeadSHA: prObj.HeadSHA}); err == nil {
		if rawPatch, err = gitops.PatchAgainst(ctx, wtDir, prObj.BaseRef); err == nil {
			genPaths, err = gitops.AttributesSet(ctx, repoDir, prObj.BaseRef, "linguist-generated", entryPaths(diff.ClassifyPaths(rawPatch, nil, nil)))
		}
	}
	if err != nil {
		return scrub(err)
	}
	stripped, dropped := diff.StripGenerated(rawPatch, genPaths)
	kept := diff.ClassifyPaths(stripped, nil, nil)
	vendPaths, _ := gitops.AttributesSet(ctx, repoDir, prObj.BaseRef, "linguist-vendored", entryPaths(kept))
	entries := diff.ClassifyPaths(stripped, vendPaths, dropped)
	lines, closeTok, d := 0, diff.CloseReadEstimate(entries), req.Config.Defaults
	if stripped != "" {
		lines = strings.Count(strings.TrimSuffix(stripped, "\n"), "\n") + 1
	}
	planOver, budget := cmp.Or(d.PlanOver, 1500), cmp.Or(d.ReadBudget, 150000)
	needPlan, overBudget := diff.PlanNeeded(lines, len(kept), closeTok, planOver, cmp.Or(d.PlanOverFiles, 40), budget)
	selModel, small, under, baseTO := cmp.Or(d.Model, "sonnet"), d.SmallModel, d.SmallUnder, 900*time.Second
	for _, r := range req.Config.Repos {
		if strings.EqualFold(r.Repo, req.Repo) {
			selModel, small = cmp.Or(r.Model, selModel), cmp.Or(r.SmallModel, small)
			if r.SmallUnder != nil {
				under = *r.SmallUnder
			}
		}
	}
	if req.ModelOverride != "" {
		selModel = req.ModelOverride
	} else if small != "" && under > 0 && lines < under {
		selModel = small
	}
	if p, err := time.ParseDuration(d.Timeout); err == nil && p > 0 {
		baseTO = p
	}
	briefing, commits, history := tracker.TaskBriefing{}, "", ""
	if req.Tracker != nil {
		briefing, err = req.Tracker.ResolveIssues(ctx, tracker.TrackerRequest{Repo: req.Repo, PR: prObj.Number, Title: prObj.Title, Body: prObj.Body, HeadRef: prObj.HeadRef})
	}
	if err == nil {
		if commits, err = gitops.CommitsAgainst(ctx, wtDir, prObj.BaseRef); err == nil {
			history, err = collectHistory(ctx, req.Forge, req.Repo, req.PR)
		}
	}
	if err != nil {
		return scrub(err)
	}
	ci, _ := req.Forge.GetCIStatus(ctx, req.Repo, prObj.HeadSHA)
	pOpts := prompt.Options{Sentinel: prompt.Sentinel, PR: strconv.Itoa(req.PR), DiffPath: ".auto-review-diff.patch", MetaPath: ".auto-review-pr.md", ReadingPlan: needPlan, ReadingOver: overBudget, ReReview: req.ReReview}
	if history != "" {
		pOpts.HistoryPath = ".auto-review-history.md"
	}
	guidance, errG := prompt.RenderGuidance(pOpts)
	task, errT := prompt.RenderTask(pOpts)
	if err := cmp.Or(errG, errT); err != nil {
		return PreparedReview{}, err
	}
	ok = true
	return PreparedReview{
		Repo: req.Repo, PR: prObj, RepoDir: repoDir, WorktreeDir: wtDir, Model: selModel,
		Timeout: diff.ReviewerTimeout(lines, needPlan, baseTO, planOver), ReadingPlan: needPlan,
		OverBudget: overBudget, CloseTokens: closeTok, PatchLines: lines, DiffPatch: stripped,
		DroppedGenerated: dropped, Files: entries, Briefing: briefing,
		Metadata: buildMeta(prObj, briefing, commits, ci, dropped, entries, closeTok, budget, overBudget),
		History:  history, Guidance: guidance, Task: task, Cleanup: cleanup,
	}, nil
}

func buildMeta(pr model.PullRequest, bq tracker.TaskBriefing, commits string, ci model.CIStatus, dropped []diff.GeneratedFile, entries []diff.FileEntry, closeTok, budget int, over bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# #%d — %s\n\nby %s · %s → %s · head %s\n\n## description\n\n%s\n",
		pr.Number, pr.Title, pr.Author, pr.HeadRef, pr.BaseRef, pr.HeadSHA, cmp.Or(strings.TrimSpace(pr.Body), "_none_"))
	if bq.Markdown != "" {
		b.WriteString("\n" + strings.TrimRight(bq.Markdown, "\n") + "\n")
	}
	fmt.Fprintf(&b, "\n## commits\n\n%s\n\n## checks\n\n", cmp.Or(commits, "_none_"))
	for _, it := range ci.Items {
		fmt.Fprintf(&b, "- %s: %s\n", it.Name, strings.TrimSuffix(it.Status+" / "+it.Conclusion, " / "))
	}
	if len(dropped) > 0 {
		b.WriteString("\n## left out of the patch\n\n")
		for _, g := range dropped {
			fmt.Fprintf(&b, "- %s (%d lines)\n", g.Path, g.Lines)
		}
	}
	b.WriteString("\n## files in the patch\n\n")
	for _, e := range entries {
		fmt.Fprintf(&b, "- %s, %d, %s\n", e.Kind, e.Lines, e.Path)
	}
	if over {
		fmt.Fprintf(&b, "\n## read budget\n\n~%d tokens > %d budget.\n", closeTok, budget)
	}
	return b.String()
}

func collectHistory(ctx context.Context, fg forge.Forge, repo string, pr int) (string, error) {
	revs, errR := fg.ListReviews(ctx, repo, pr)
	rc, errRC := fg.ListReviewComments(ctx, repo, pr)
	ic, errIC := fg.ListIssueComments(ctx, repo, pr)
	if err := cmp.Or(errR, errRC, errIC); err != nil {
		return "", err
	}
	type hEntry struct {
		when         time.Time
		header, body string
	}
	var all []hEntry
	for _, r := range revs {
		if r.Body != "" && !r.SubmittedAt.IsZero() {
			all = append(all, hEntry{r.SubmittedAt, fmt.Sprintf("review by %s, against %.7s", r.Author, r.CommitID), r.Body})
		}
	}
	for _, c := range append(rc, ic...) {
		header := fmt.Sprintf("comment by %s", c.Author)
		if c.Path != "" {
			loc := c.Path
			if c.Line > 0 {
				loc = fmt.Sprintf("%s:%d", c.Path, c.Line)
			}
			header = fmt.Sprintf("comment #%d by %s, on %s", c.ID, c.Author, loc)
			if c.InReplyToID > 0 {
				header += fmt.Sprintf(", reply to #%d", c.InReplyToID)
			}
		}
		all = append(all, hEntry{c.CreatedAt, header, c.Body})
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].when.Before(all[j].when) })
	total, keep := 0, 0
	for i := len(all) - 1; i >= 0; i-- {
		n := min(len(all[i].body), 8000) + 120
		if total+n > 60000 && keep > 0 {
			break
		}
		total, keep = total+n, keep+1
	}
	var b strings.Builder
	if keep < len(all) {
		fmt.Fprintf(&b, "_Left out %d oldest entries._\n\n", len(all)-keep)
	}
	for _, e := range all[len(all)-keep:] {
		body, cat := e.body, "HUMAN"
		if len(body) > 8000 {
			body = body[:8000] + "\n[…truncated]"
		}
		if prompt.IsAutomatedReview(body) {
			cat = "AUTO-REVIEW"
		} else if strings.Contains(e.header, "[bot]") || strings.Contains(e.header, "github-actions") || strings.Contains(e.header, "guard") || strings.Contains(e.header, "ci-") {
			cat = "CI-GUARD"
		}
		fmt.Fprintf(&b, "## [%s] %s, %s\n\n%s\n\n", cat, e.header, e.when.UTC().Format(time.RFC3339), body)
	}
	return b.String(), nil
}

func entryPaths(entries []diff.FileEntry) (p []string) {
	for _, e := range entries {
		p = append(p, e.Path)
	}
	return p
}
