package forgetest

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

// RecordedReaction records a comment reaction posted to FakeForge.
type RecordedReaction struct {
	IsReviewComment bool
	CommentID       int64
	Reaction        string
}

// FakeForge implements forge.Forge in memory for unit and daemon tests.
type FakeForge struct {
	Mu                                                       sync.Mutex
	Identity                                                 model.Identity
	Token, ETag, LastIfNoneMatch                             string
	NotModified, LastWas304                                  bool
	RateLimit                                                model.RateLimitInfo
	DefaultCI                                                model.CIState
	PR                                                       model.PullRequest
	PRs                                                      []model.PullRequest
	Secrets                                                  []string
	CIBySHA                                                  map[string]model.CIStatus
	ReviewsByPR                                              map[int][]model.Review
	ReviewCommsByPR, IssueCommsByPR                          map[int][]model.Comment
	BaseMerges                                               map[string]bool
	CommitTrees, CompareDiffs                                map[string]string
	Err, ListErr, HealthErr, SubmitErr, CheckErr, ReactionErr error
	ListCalls, GetPRCalls, SubmitCalls, CheckCalls           int
	GetPRCallsByPR, ListReviewCalls                          map[int]int
	GetCICalls                                               map[string]int
	LastListOpts                                             forge.ListOptions
	OnListOpen, OnGetPR                                      func()
	Submitted                                                []forge.SubmitReviewRequest
	CheckRuns                                                []forge.CheckRunRequest
	Reactions                                                []RecordedReaction
}

// NewFakeForge returns a FakeForge initialized with default maps and token.
func NewFakeForge(id model.Identity) *FakeForge {
	return &FakeForge{
		Identity: id, Token: "fake-git-tok", DefaultCI: model.CIUnknown,
		CIBySHA: map[string]model.CIStatus{}, ReviewsByPR: map[int][]model.Review{},
		ReviewCommsByPR: map[int][]model.Comment{}, IssueCommsByPR: map[int][]model.Comment{},
		BaseMerges: map[string]bool{}, CommitTrees: map[string]string{}, CompareDiffs: map[string]string{}, GetPRCallsByPR: map[int]int{},
		ListReviewCalls: map[int]int{}, GetCICalls: map[string]int{},
	}
}

func withRepo[T any](f *FakeForge, repo string, fn func() (T, error)) (T, error) {
	var zero T
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return zero, err
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	v, err := fn()
	return v, f.scrub(err)
}

func (f *FakeForge) Name() string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Identity.IsApp {
		return "github-app"
	}
	return "github-pat"
}

func (f *FakeForge) WhoAmI(_ context.Context) (model.Identity, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return f.Identity, f.scrub(f.Err)
}

func (f *FakeForge) GitToken(_ context.Context) (string, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return f.Token, f.scrub(f.Err)
}

func (f *FakeForge) GetPR(_ context.Context, repo string, n int) (model.PullRequest, error) {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return model.PullRequest{}, err
	}
	f.Mu.Lock()
	cb, err, prs, single := f.OnGetPR, f.scrub(f.Err), slices.Clone(f.PRs), f.PR
	f.GetPRCalls++
	f.GetPRCallsByPR[n]++
	f.Mu.Unlock()
	if cb != nil {
		cb()
	}
	if err != nil {
		return model.PullRequest{}, err
	}
	for _, pr := range append(prs, single) {
		if pr.Number == n && pr.Number != 0 {
			return pr, nil
		}
	}
	return model.PullRequest{}, fmt.Errorf("pr %s#%d not found", repo, n)
}

func (f *FakeForge) GetCIStatus(_ context.Context, repo, sha string) (model.CIStatus, error) {
	return withRepo(f, repo, func() (model.CIStatus, error) {
		f.GetCICalls[sha]++
		if st, ok := f.CIBySHA[sha]; f.Err == nil && ok {
			return st, nil
		}
		return model.CIStatus{State: f.DefaultCI}, f.Err
	})
}

func (f *FakeForge) ListOpenPRs(_ context.Context, repo string, opts forge.ListOptions, etag string) (forge.PRListResult, error) {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return forge.PRListResult{}, err
	}
	f.Mu.Lock()
	cb := f.OnListOpen
	f.ListCalls++
	f.LastListOpts, f.LastIfNoneMatch = opts, etag
	f.LastWas304 = etag != "" && etag == f.ETag && f.NotModified
	hit304, err, curETag, rl, prs := f.LastWas304, cmp.Or(f.scrub(f.Err), f.scrub(f.ListErr)), f.ETag, f.RateLimit, slices.Clone(f.PRs)
	f.Mu.Unlock()
	if cb != nil {
		cb()
	}
	if err != nil || hit304 {
		return forge.PRListResult{ETag: curETag, NotModified: hit304, RateLimit: rl}, err
	}
	var out []model.PullRequest
	for _, pr := range prs {
		if opts.Assignee == "" || slices.ContainsFunc(pr.Assignees, func(a string) bool { return strings.EqualFold(a, opts.Assignee) }) {
			out = append(out, pr)
		}
	}
	return forge.PRListResult{PRs: out, ETag: curETag, RateLimit: rl}, nil
}

func (f *FakeForge) ListReviews(_ context.Context, repo string, pr int) ([]model.Review, error) {
	return withRepo(f, repo, func() ([]model.Review, error) {
		f.ListReviewCalls[pr]++
		return slices.Clone(f.ReviewsByPR[pr]), f.Err
	})
}

func (f *FakeForge) ListReviewComments(_ context.Context, repo string, pr int) ([]model.Comment, error) {
	return withRepo(f, repo, func() ([]model.Comment, error) { return slices.Clone(f.ReviewCommsByPR[pr]), f.Err })
}

func (f *FakeForge) ListIssueComments(_ context.Context, repo string, pr int) ([]model.Comment, error) {
	return withRepo(f, repo, func() ([]model.Comment, error) { return slices.Clone(f.IssueCommsByPR[pr]), f.Err })
}

func (f *FakeForge) AddCommentReaction(_ context.Context, repo string, commentID int64, reaction string, isReviewComment bool) error {
	_, err := withRepo(f, repo, func() (int, error) {
		if commentID <= 0 {
			return 0, fmt.Errorf("invalid comment ID %d", commentID)
		}
		if strings.TrimSpace(reaction) == "" {
			return 0, fmt.Errorf("reaction is empty")
		}
		if err := cmp.Or(f.ReactionErr, f.Err); err != nil {
			return 0, err
		}
		f.Reactions = append(f.Reactions, RecordedReaction{
			IsReviewComment: isReviewComment,
			CommentID:       commentID,
			Reaction:        reaction,
		})
		return 0, nil
	})
	return err
}

func (f *FakeForge) SubmitReview(_ context.Context, repo string, _ int, req forge.SubmitReviewRequest) (forge.SubmitReviewResult, error) {
	return withRepo(f, repo, func() (forge.SubmitReviewResult, error) {
		f.SubmitCalls++
		if f.SubmitErr != nil {
			return forge.SubmitReviewResult{}, f.SubmitErr
		}
		ev := map[model.VerdictKind]string{model.VerdictClean: "APPROVE", model.VerdictFindings: "REQUEST_CHANGES"}[req.Verdict.Kind]
		if req.Verdict.Kind == model.VerdictFindings && req.Verdict.NonBlocking {
			ev = "COMMENT"
		}
		if ev == "" || (!f.Identity.IsApp && req.PRAuthor != "" && strings.EqualFold(req.PRAuthor, f.Identity.Login)) {
			ev = "COMMENT"
		}
		f.Submitted = append(f.Submitted, req)
		return forge.SubmitReviewResult{EventPosted: ev, HTTPStatus: 200, InlineCount: len(req.Comments)}, nil
	})
}

func (f *FakeForge) PublishCheckRun(_ context.Context, repo string, req forge.CheckRunRequest) error {
	_, err := withRepo(f, repo, func() (int, error) {
		f.CheckCalls++
		if !f.Identity.IsApp {
			return 0, fmt.Errorf("check runs require github-app")
		}
		if err := cmp.Or(f.CheckErr, f.Err); err != nil {
			return 0, err
		}
		f.CheckRuns = append(f.CheckRuns, req)
		return 0, nil
	})
	return err
}

func (f *FakeForge) OnlyBaseMergesSince(_ context.Context, repo, _, oldSHA, newSHA string) (bool, error) {
	return withRepo(f, repo, func() (bool, error) { return f.BaseMerges[oldSHA+".."+newSHA], f.Err })
}

func (f *FakeForge) GetCommitTree(_ context.Context, repo, sha string) (string, error) {
	return withRepo(f, repo, func() (string, error) { return f.CommitTrees[sha], f.Err })
}

func (f *FakeForge) CompareDiff(_ context.Context, repo, base, head string) (string, error) {
	return withRepo(f, repo, func() (string, error) { return f.CompareDiffs[base+"..."+head], f.Err })
}

func (f *FakeForge) Health(_ context.Context, repo string) error {
	_, err := withRepo(f, cmp.Or(repo, "acme/api"), func() (int, error) { return 0, cmp.Or(f.HealthErr, f.Err) })
	return err
}

func (f *FakeForge) scrub(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, s := range f.Secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		}
	}
	if se, ok := err.(*forge.SubmitError); ok {
		cp := *se
		cp.Message = msg
		return &cp
	}
	if msg == err.Error() {
		return err
	}
	return fmt.Errorf("%s", msg)
}
