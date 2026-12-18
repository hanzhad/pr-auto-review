package forge

import (
	"context"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

// Forge defines repository hosting operations required in M4a.
type Forge interface {
	Name() string
	WhoAmI(ctx context.Context) (model.Identity, error)
	GitToken(ctx context.Context) (string, error)
	GetPR(ctx context.Context, repo string, pr int) (model.PullRequest, error)
	GetCIStatus(ctx context.Context, repo string, headSHA string) (model.CIStatus, error)
	ListReviews(ctx context.Context, repo string, pr int) ([]model.Review, error)
	Health(ctx context.Context, repo string) error
}
