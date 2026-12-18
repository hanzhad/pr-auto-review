package forge

import (
	"context"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

// Forge defines repository hosting operations required through M7a.
type Forge interface {
	Name() string
	WhoAmI(ctx context.Context) (model.Identity, error)
	GitToken(ctx context.Context) (string, error)
	GetPR(ctx context.Context, repo string, pr int) (model.PullRequest, error)
	GetCIStatus(ctx context.Context, repo string, headSHA string) (model.CIStatus, error)
	ListReviews(ctx context.Context, repo string, pr int) ([]model.Review, error)
	ListReviewComments(ctx context.Context, repo string, pr int) ([]model.Comment, error)
	ListIssueComments(ctx context.Context, repo string, pr int) ([]model.Comment, error)
	Health(ctx context.Context, repo string) error
}
