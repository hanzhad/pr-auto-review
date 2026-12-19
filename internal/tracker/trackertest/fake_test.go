package trackertest_test

import (
	"fmt"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/tracker"
	"github.com/hanzhad/pr-auto-review/internal/tracker/trackertest"
)

func TestFakeTrackerContract(t *testing.T) {
	fakeSec := "tr-fake-" + "SecretKey99"
	var fake *trackertest.FakeTracker

	trackertest.RunContract(t, trackertest.ContractConfig{
		Name: "fake-tracker",
		NewAdapter: func(_ *testing.T, _ *trackertest.FixtureServer) tracker.Tracker {
			fake = &trackertest.FakeTracker{
				TrackerName: "fake-tracker",
				Secrets:     []string{fakeSec},
				Issues: map[string]trackertest.FakeIssue{
					"ENG-12": {Title: "Issue ENG-12", State: "open", Body: "Verify ENG-12"},
					"ENG-15": {Title: "Issue ENG-15", State: "open", Body: "Verify ENG-15"},
					"ENG-21": {Title: "Issue ENG-21", State: "open", Body: "Verify ENG-21"},
					"ENG-22": {Title: "Issue ENG-22", State: "open", Body: "Verify ENG-22"},
					"ENG-23": {Title: "Issue ENG-23", State: "open", Body: "Verify ENG-23"},
					"ENG-44": {Title: "Hidden ENG-44", State: "open", Unreadable: true},
				},
			}
			return fake
		},
		NewMissingSecret: func(_ *testing.T, _ *trackertest.FixtureServer) tracker.Tracker {
			return &trackertest.FakeTracker{
				TrackerName:   "fake-tracker",
				Secrets:       []string{fakeSec},
				MissingSecret: true,
			}
		},
		SetFaultStatus: func(status int) {
			if fake == nil {
				return
			}
			if status == 0 {
				fake.SetFault(nil, nil)
				return
			}
			fake.SetFault(
				fmt.Errorf("fake HTTP %d: %s", status, fakeSec),
				fmt.Errorf("fake health HTTP %d: %s", status, fakeSec),
			)
		},
		SamplePRTitle: "[ENG-12] Fix ENG-15",
		SamplePRBody:  "Refs ENG-12, ENG-21, ENG-22, ENG-23.",
		SampleHeadRef: "feat/ENG-21-contract",
		ExpectedIDs:   []string{"ENG-12", "ENG-15", "ENG-21"},
		OverflowIDs:   []string{"ENG-22", "ENG-23"},
		UnreadableID:  "ENG-44",
		SecretValues:  []string{fakeSec},
	})

	_, _, fetches := fake.Calls()
	if fetches == 0 {
		t.Fatal("expected FakeTracker FetchCalls > 0 after contract run")
	}
}
