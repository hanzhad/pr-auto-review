package factory

import (
	"fmt"
	"net/http"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
	"github.com/hanzhad/pr-auto-review/internal/tracker/githubissues"
	"github.com/hanzhad/pr-auto-review/internal/tracker/linear"
)

// New constructs a Tracker implementation for the configured tracker kind.
func New(kind string, profile model.AuthProfile, store secret.Store, httpClient *http.Client) (tracker.Tracker, error) {
	switch kind {
	case "github-issues":
		return githubissues.New(profile, store, httpClient)
	case "linear":
		return linear.New(profile, store, httpClient)
	default:
		return nil, fmt.Errorf("unsupported tracker %q", kind)
	}
}
