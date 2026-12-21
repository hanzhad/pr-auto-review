package forgetest_test

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func TestFakeForgeContract(t *testing.T) {
	fakeSec := "fg-fake-" + "SecretTok99"
	t1 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, isApp := range []bool{false, true} {
		name, login, slug := "github-pat", "alice", ""
		if isApp {
			name, login, slug = "github-app", "review-app[bot]", "review-app"
		}
		t.Run(name, func(t *testing.T) {
			var fake *forgetest.FakeForge
			forgetest.RunContract(t, forgetest.ContractConfig{
				Name: name, SupportsCheckRun: isApp, SupportsSelfPRCommentFallback: !isApp,
				ExpectedLogin: login, ExpectedAppSlug: slug, ExpectIsApp: isApp,
				ExpectedGitToken: "fake-git-tok", SecretValues: []string{fakeSec},
				NewAdapter: func(_ *testing.T, _ *forgetest.FixtureServer) forge.Forge {
					fake = forgetest.NewFakeForge(model.Identity{Login: login, AppSlug: slug, IsApp: isApp})
					fake.Secrets, fake.ETag, fake.NotModified = []string{fakeSec}, `"etag-contract"`, true
					fake.RateLimit = model.RateLimitInfo{CoreLimit: 5000, CoreRemaining: 4980, CoreResetAt: 1700001234}
					fake.PRs = []model.PullRequest{
						{Number: 7, Title: "Contract PR", Body: "Closes #14", Author: "dev", HeadSHA: "sha7", HeadRef: "feat/c", BaseRef: "v2", UpdatedAt: t1, Labels: []string{"go"}, Assignees: []string{"alice"}},
						{Number: 8, Title: "Second PR", Author: "bob", HeadSHA: "sha8", HeadRef: "feat/b", BaseRef: "v2", UpdatedAt: t1, Assignees: []string{"bob"}},
					}
					fake.ReviewsByPR[7] = []model.Review{{ID: 1, Author: "alice", CommitID: "sha7", State: "COMMENTED", Body: "r1", SubmittedAt: t1}, {ID: 2, Author: "bob", CommitID: "sha7", State: "APPROVED", Body: "r2", SubmittedAt: t1}}
					fake.ReviewCommsByPR[7] = []model.Comment{{ID: 11, Author: "alice", Path: "a.go", Body: "rc1", CreatedAt: t1}, {ID: 12, Author: "bob", Path: "b.go", Body: "rc2", CreatedAt: t1}}
					fake.IssueCommsByPR[7] = []model.Comment{{ID: 21, Author: "alice", Body: "ic1", CreatedAt: t1}, {ID: 22, Author: "bob", Body: "ic2", CreatedAt: t1}}
					fake.BaseMerges["old1..new-base"] = true
					fake.CommitTrees["sha7"] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
					fake.CompareDiffs["v2...sha7"] = "diff --git a/a.go b/a.go\n"
					return fake
				},
				RotateSecret: func(_ *testing.T, _ *forgetest.FixtureServer) (string, string) {
					fake.Mu.Lock()
					fake.Identity.Login, fake.Token = "rotated-"+login, "rotated-git-tok"
					fake.Mu.Unlock()
					return "rotated-" + login, "rotated-git-tok"
				},
				SetFault: func(st int, _ map[string]string, body string) {
					fake.Mu.Lock()
					if st == 0 {
						fake.HealthErr = nil
					} else {
						fake.HealthErr = fmt.Errorf("HTTP %d: %s", st, body)
					}
					fake.Mu.Unlock()
				},
				SetSubmitFault: func(st int, _ map[string]string, body string) {
					fake.Mu.Lock()
					if st == 0 {
						fake.SubmitErr = nil
					} else {
						var wrapped error
						if st == http.StatusTooManyRequests {
							wrapped = model.ErrRateLimited
						}
						fake.SubmitErr = &forge.SubmitError{Kind: "fake_err", HTTPStatus: st, Retryable: st >= 500 || st == 429, Message: body, Err: wrapped}
					}
					fake.Mu.Unlock()
				},
				SetCIState: func(sha string, st model.CIState) {
					fake.Mu.Lock()
					fake.CIBySHA[sha] = model.CIStatus{State: st}
					fake.Mu.Unlock()
				},
			})
			if fake.SubmitCalls == 0 || len(slices.Clone(fake.Submitted)) == 0 {
				t.Fatal("expected FakeForge SubmitCalls > 0 after contract run")
			}
		})
	}
}
