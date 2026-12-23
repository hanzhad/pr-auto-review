package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/diff"
	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
)

var ErrMalformedVerdict = errors.New("malformed review verdict")

type RunRequest struct {
	Repo, CloneRoot, RemoteURL, MaterialRoot string
	PR                                       int
	ReReview                                 bool
	Config                                   model.Config
	Store                                    secret.Store
	Forge                                    forge.Forge
	Tracker                                  tracker.Tracker
	Harness                                  harness.Harness
	Route                                    *model.RouteConfig
}

type RunResult struct {
	Repo            string
	PR              int
	HeadSHA         string
	Model           string
	Verdict         model.Verdict
	EventPosted     string
	CheckRunPosted  bool
	CheckConclusion string
	OutputTokens    int
	CostUSD         float64
}

type scrubbedErr struct {
	msg string
	err error
}

func (e *scrubbedErr) Error() string { return e.msg }
func (e *scrubbedErr) Unwrap() error { return e.err }

func scrubWrap(sc *secret.Scrubber, err error) error {
	if err == nil {
		return nil
	}
	return &scrubbedErr{msg: cmp.Or(sc, secret.NewScrubber()).Scrub(err.Error()), err: err}
}

func Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if ctx = cmp.Or(ctx, context.Background()); req.Forge == nil || req.Harness == nil {
		return RunResult{}, errors.New("invalid review run request")
	}
	sc := harness.ScrubberOf(req.Store)
	modelOverride := ""
	if req.Route != nil {
		modelOverride = req.Route.EffectiveModel()
	}
	prep, err := Prepare(ctx, PrepareRequest{
		Repo: req.Repo, CloneRoot: req.CloneRoot, RemoteURL: req.RemoteURL,
		ModelOverride: modelOverride,
		PR:            req.PR, ReReview: req.ReReview, Config: req.Config, Forge: req.Forge, Tracker: req.Tracker,
	})
	if err != nil {
		return RunResult{}, scrubWrap(sc, err)
	}
	defer func() { _ = prep.Cleanup() }()

	d := req.Config.Defaults
	skipIfOnly, pubCheckRun, checkRunName, harnessAuth := d.SkipIfOnly, d.PublishCheckRun, cmp.Or(d.CheckRunName, "auto-review"), d.HarnessAuth
	for _, r := range req.Config.Repos {
		if strings.EqualFold(r.Repo, req.Repo) {
			if r.SkipIfOnly != nil {
				skipIfOnly = r.SkipIfOnly
			}
			if r.PublishCheckRun != nil {
				pubCheckRun = *r.PublishCheckRun
			}
			harnessAuth = cmp.Or(r.HarnessAuth, harnessAuth)
			break
		}
	}
	if req.Route != nil {
		harnessAuth = req.Route.HarnessAuth
	}

	var verdict model.Verdict
	var reviewBody string
	var outTokens int
	var costUSD float64
	if allGenerated(prep.Files) {
		verdict = model.Verdict{Kind: model.VerdictSkippedGenerated, Summary: "**Skipped — generated files only.**"}
		reviewBody = verdict.Summary
	} else if len(skipIfOnly) > 0 && allMatchSkip(prep.Files, skipIfOnly) {
		verdict = model.Verdict{Kind: model.VerdictSkippedLowRisk, Summary: "**Skipped — low-risk files only.**"}
		reviewBody = verdict.Summary
	} else {
		matDir, matCleanup, err := sandbox.PrepareMaterial(prep.WorktreeDir, req.MaterialRoot)
		if err != nil {
			return RunResult{}, scrubWrap(sc, err)
		}
		defer func() { _ = matCleanup() }()
		if err := writeMaterialFiles(matDir, prep); err != nil {
			return RunResult{}, scrubWrap(sc, err)
		}
		rm, err := req.Harness.ResolveModel(prep.Model)
		if err != nil {
			return RunResult{}, scrubWrap(sc, err)
		}
		rvBase := os.TempDir()
		if rv := filepath.Join("/home", "rv"); isReviewerHome(rv) {
			rvBase = rv
		}
		homeDir := filepath.Join(rvBase, fmt.Sprintf("auto-review-rv-%d-%d", os.Getpid(), time.Now().UnixNano()))
		defer func() { _ = os.RemoveAll(homeDir) }()

		execCtx, cancel := context.WithTimeout(ctx, cmp.Or(prep.Timeout, 900*time.Second))
		defer cancel()
		rtDir := cmp.Or(req.Config.Secrets.RuntimeDir, config.DefaultRuntimeDir())
		out, err := req.Harness.Execute(execCtx, harness.InvocationRequest{
			Model: rm, Task: prep.Task, Guidance: prep.Guidance, WorkDir: matDir, HomeDir: homeDir, RuntimeDir: rtDir,
		})
		if err != nil {
			if errors.Is(err, model.ErrAuthFault) {
				tokSecret := ""
				if harnessAuth != "" {
					tokSecret = req.Config.Auth[harnessAuth].TokenSecret
				}
				credKey := harness.CredKey(tokSecret, req.Store)
				if harnessAuth != "" {
					_ = harness.LatchAuthFault(rtDir, harnessAuth, req.Harness.Name(), credKey, err.Error(), sc)
				} else {
					_ = harness.LatchFault(rtDir, req.Harness.Name(), cmp.Or(rm.ID, prep.Model), credKey, err.Error(), sc)
				}
			} else if errors.Is(err, model.ErrModelInvalid) {
				_ = harness.LatchModelFault(rtDir, req.Harness.Name(), cmp.Or(rm.ID, prep.Model), err.Error(), sc)
			} else if errors.Is(err, model.ErrQuotaExhausted) {
				retryAfter := harness.DefaultQuotaCooldown
				var qe model.QuotaExhaustedError
				if errors.As(err, &qe) && qe.RetryAfter > 0 {
					retryAfter = qe.RetryAfter
				}
				_ = harness.LatchCooldown(rtDir, req.Harness.Name(), harnessAuth, cmp.Or(prep.Model, rm.ID), time.Now().UTC().Add(retryAfter), err.Error(), sc)
			}
			return RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: prep.PR.HeadSHA, Model: prep.Model}, scrubWrap(sc, err)
		}
		outTokens, costUSD = out.OutputTokens, out.CostUSD
		planBlock := diff.ExtractReadingPlan(out.RawResult, prompt.Sentinel)
		reviewBody = stripPreamble(out.RawResult, prompt.Sentinel)
		verdict = req.Harness.ParseVerdict(reviewBody)
		if verdict.Kind == model.VerdictMalformed {
			return RunResult{
				Repo: req.Repo, PR: req.PR, HeadSHA: prep.PR.HeadSHA, Model: prep.Model,
				Verdict: verdict, OutputTokens: outTokens, CostUSD: costUSD,
			}, fmt.Errorf("%w: %s", ErrMalformedVerdict, cmp.Or(verdict.Summary, "unrecognized verdict"))
		}
		reviewBody, _ = diff.ScopeCheck(reviewBody, prep.Files)
		if planBlock != "" {
			reviewBody = strings.TrimRight(reviewBody, "\n") + "\n\n" + planBlock
		}
	}

	summaryBody := reviewBody
	var inlineComments []model.InlineComment
	if verdict.Kind == model.VerdictFindings && prep.DiffPatch != "" {
		dm := diff.ParseHunkLines(prep.DiffPatch)
		summaryBody, inlineComments = SplitInlineFindings(reviewBody, dm)
	}

	body := prompt.FormatReview(summaryBody, prep.PR.HeadSHA)
	fallbackBody := body
	if len(inlineComments) > 0 {
		fallbackBody = prompt.FormatReview(reviewBody, prep.PR.HeadSHA)
	}
	subRes, err := req.Forge.SubmitReview(ctx, req.Repo, req.PR, forge.SubmitReviewRequest{
		CommitID: prep.PR.HeadSHA, Body: body, FallbackBody: fallbackBody,
		Verdict: verdict, PRAuthor: prep.PR.Author, Comments: inlineComments,
	})
	if err != nil {
		return RunResult{
			Repo: req.Repo, PR: req.PR, HeadSHA: prep.PR.HeadSHA, Model: prep.Model,
			Verdict: verdict, OutputTokens: outTokens, CostUSD: costUSD,
		}, scrubWrap(sc, err)
	}
	var checkPosted bool
	var conclusion string
	if pubCheckRun {
		var title string
		conclusion, title = checkRunMeta(verdict)
		summary := strings.TrimSpace(reviewBody)
		if len(summary) > 60000 {
			summary = summary[:60000]
		}
		if err := req.Forge.PublishCheckRun(ctx, req.Repo, forge.CheckRunRequest{
			HeadSHA: prep.PR.HeadSHA, Name: checkRunName, Status: "completed",
			Conclusion: conclusion, Title: title, Summary: summary,
		}); err != nil {
			return RunResult{
				Repo: req.Repo, PR: req.PR, HeadSHA: prep.PR.HeadSHA, Model: prep.Model,
				Verdict: verdict, EventPosted: subRes.EventPosted, OutputTokens: outTokens, CostUSD: costUSD,
			}, scrubWrap(sc, err)
		}
		checkPosted = true
	}
	return RunResult{
		Repo: req.Repo, PR: req.PR, HeadSHA: prep.PR.HeadSHA, Model: prep.Model,
		Verdict: verdict, EventPosted: subRes.EventPosted,
		CheckRunPosted: checkPosted, CheckConclusion: conclusion,
		OutputTokens: outTokens, CostUSD: costUSD,
	}, nil
}

func writeMaterialFiles(matDir string, prep PreparedReview) error {
	files := map[string]string{
		".auto-review-pr.md":      prep.Metadata,
		".auto-review-diff.patch": prep.DiffPatch,
	}
	if prep.History != "" {
		files[".auto-review-history.md"] = prep.History
	}
	for name, content := range files {
		p := filepath.Join(matDir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return err
		}
		if err := os.Chmod(p, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func isReviewerHome(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 10002
}

func stripPreamble(raw, sentinel string) string {
	lines := strings.Split(raw, "\n")
	for i, l := range lines {
		if strings.TrimSuffix(l, "\r") == sentinel {
			return strings.Join(lines[i+1:], "\n")
		}
	}
	return raw
}

func checkRunMeta(v model.Verdict) (conclusion, title string) {
	switch v.Kind {
	case model.VerdictClean:
		return "success", "No findings"
	case model.VerdictFindings:
		if v.NonBlocking {
			return "neutral", fmt.Sprintf("%d non-blocking finding(s)", v.Findings)
		}
		return "failure", fmt.Sprintf("%d finding(s)", v.Findings)
	default:
		return "neutral", "Review skipped"
	}
}

func allGenerated(files []diff.FileEntry) bool {
	if len(files) == 0 {
		return false
	}
	for _, f := range files {
		if f.Kind != diff.KindGenerated {
			return false
		}
	}
	return true
}

func allMatchSkip(files []diff.FileEntry, globs []string) bool {
	if len(files) == 0 {
		return false
	}
	for _, f := range files {
		if f.Kind == diff.KindGenerated {
			continue
		}
		if !MatchesAnyGlob(f.Path, globs) {
			return false
		}
	}
	return true
}

func MatchesAnyGlob(filePath string, globs []string) bool {
	clean := path.Clean(filepath.ToSlash(filePath))
	targetSegs := strings.Split(clean, "/")
	base := path.Base(clean)
	for _, g := range globs {
		pat := strings.TrimSpace(filepath.ToSlash(g))
		if pat == "" {
			continue
		}
		if !strings.Contains(pat, "/") {
			if ok, _ := path.Match(pat, base); ok {
				return true
			}
			continue
		}
		if segMatch(strings.Split(path.Clean(pat), "/"), targetSegs) {
			return true
		}
	}
	return false
}

func segMatch(pat, tgt []string) bool {
	if len(pat) == 0 {
		return len(tgt) == 0
	}
	if pat[0] == "**" {
		if segMatch(pat[1:], tgt) {
			return true
		}
		return len(tgt) > 0 && segMatch(pat, tgt[1:])
	}
	if len(tgt) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], tgt[0])
	return err == nil && ok && segMatch(pat[1:], tgt[1:])
}
