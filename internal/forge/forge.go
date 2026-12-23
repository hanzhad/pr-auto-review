package forge

import (
	"context"
	"strings"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

type repoContextKey struct{}

// WithRepo returns a derived context carrying the target repository slug.
func WithRepo(ctx context.Context, repo string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, repoContextKey{}, strings.TrimSpace(repo))
}

// RepoFromContext returns the repository slug carried by ctx, if any.
func RepoFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	repo, _ := ctx.Value(repoContextKey{}).(string)
	return repo
}

// Forge defines repository hosting operations required through M8a.
type Forge interface {
	Name() string
	WhoAmI(ctx context.Context) (model.Identity, error)
	GitToken(ctx context.Context) (string, error)
	GetPR(ctx context.Context, repo string, pr int) (model.PullRequest, error)
	GetCIStatus(ctx context.Context, repo string, headSHA string) (model.CIStatus, error)
	ListReviews(ctx context.Context, repo string, pr int) ([]model.Review, error)
	ListReviewComments(ctx context.Context, repo string, pr int) ([]model.Comment, error)
	ListIssueComments(ctx context.Context, repo string, pr int) ([]model.Comment, error)
	AddCommentReaction(ctx context.Context, repo string, commentID int64, reaction string, isReviewComment bool) error
	SubmitReview(ctx context.Context, repo string, pr int, req SubmitReviewRequest) (SubmitReviewResult, error)
	PublishCheckRun(ctx context.Context, repo string, req CheckRunRequest) error
	ListOpenPRs(ctx context.Context, repo string, opts ListOptions, etag string) (PRListResult, error)
	OnlyBaseMergesSince(ctx context.Context, repo, base, oldSHA, newSHA string) (bool, error)
	GetCommitTree(ctx context.Context, repo, sha string) (string, error)
	CompareDiff(ctx context.Context, repo, base, head string) (string, error)
	Health(ctx context.Context, repo string) error
}

type ListOptions struct {
	Assignee string
	PerPage  int
}
type PRListResult struct {
	PRs         []model.PullRequest
	ETag        string
	NotModified bool
	RateLimit   model.RateLimitInfo
}

type SubmitReviewRequest struct {
	CommitID     string
	Body         string
	FallbackBody string
	Verdict      model.Verdict
	PRAuthor     string
	Comments     []model.InlineComment
}

type SubmitReviewResult struct {
	EventPosted  string
	HTTPStatus   int
	InlineCount  int
	FallbackUsed bool
}

type CheckRunRequest struct {
	HeadSHA    string
	Name       string
	Status     string
	Conclusion string
	Title      string
	Summary    string
}

type SubmitError struct {
	Kind       string
	HTTPStatus int
	Retryable  bool
	Message    string
	Err        error
}

func (e *SubmitError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Kind
}

func (e *SubmitError) Unwrap() error { return e.Err }
