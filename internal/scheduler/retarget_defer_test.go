package scheduler_test

import (
	"sync/atomic"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/review"
)

func TestSchedulerRetargetBypassPersistsAcrossDeferredTicks(t *testing.T) {
	fg := newNoMarkSkipForge(model.Identity{Login: "bot[bot]", AppSlug: "bot", IsApp: true})
	fg.ETag, fg.PRs = `"e1"`, []model.PullRequest{{Number: 1, Author: "bob", HeadSHA: "new", HeadRef: "f/x", BaseRef: "main"}}
	fg.ReviewsByPR[1] = []model.Review{{ID: 1, Author: "bot[bot]", CommitID: "old", State: "APPROVED", Body: nomarkAutoBody("**No findings.**", "old")}}
	fg.treesBySHA["old"], fg.treesBySHA["new"] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var n atomic.Int32
	sched, cfg, got := nomarkTestSched(fg, func(review.RunRequest) { n.Add(1) }), nomarkSchedConfig(t.TempDir(), model.RepoConfig{Repo: "acme/api"}), [3]int32{}
	_, e1 := sched.Tick(t.Context(), cfg)
	got[0], fg.ETag, fg.PRs[0].BaseRef, fg.CIBySHA["new"] = n.Load(), `"e2"`, "release", model.CIStatus{State: model.CIPending}
	_, e2 := sched.Tick(t.Context(), cfg)
	got[1], fg.ETag, fg.CIBySHA["new"] = n.Load(), `"e3"`, model.CIStatus{State: model.CISettled}
	_, e3 := sched.Tick(t.Context(), cfg)
	if got[2] = n.Load(); e1 != nil || e2 != nil || e3 != nil || got != [3]int32{0, 0, 1} {
		t.Fatalf("errs=(%v,%v,%v) got=%v, want [0 0 1]", e1, e2, e3, got)
	}
}
