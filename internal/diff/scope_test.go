package diff_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/diff"
)

func TestExtractReadingPlan(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		sentinel string
		want     string
	}{
		{
			name: "valid_before_sentinel_strips_details_tags",
			raw: strings.Join([]string{
				"READING-PLAN-BEGIN",
				"- criteria: #14 -> internal/review/prepare.go",
				"<details>",
				"- order: entry points first",
				"</details>",
				"READING-PLAN-END",
				"AUTO-REVIEW-BEGIN",
				"**No findings.** — ok.",
				"READING-PLAN-BEGIN",
				"quoted plan in review",
				"READING-PLAN-END",
			}, "\n"),
			sentinel: "AUTO-REVIEW-BEGIN",
			want:     "<details><summary>Reading plan</summary>\n\n- criteria: #14 -> internal/review/prepare.go\n- order: entry points first\n</details>\n",
		},
		{
			name: "first_block_wins_when_empty_sentinel_defaults",
			raw: strings.Join([]string{
				"READING-PLAN-BEGIN",
				"- first plan",
				"READING-PLAN-END",
				"READING-PLAN-BEGIN",
				"- second plan",
				"READING-PLAN-END",
				"AUTO-REVIEW-BEGIN",
				"body",
			}, "\n"),
			sentinel: "",
			want:     "<details><summary>Reading plan</summary>\n\n- first plan\n</details>\n",
		},
		{
			name: "plan_only_after_sentinel_ignored",
			raw: strings.Join([]string{
				"AUTO-REVIEW-BEGIN",
				"READING-PLAN-BEGIN",
				"- after sentinel",
				"READING-PLAN-END",
			}, "\n"),
			sentinel: "AUTO-REVIEW-BEGIN",
			want:     "",
		},
		{
			name: "missing_sentinel_returns_empty",
			raw: strings.Join([]string{
				"READING-PLAN-BEGIN",
				"- orphan plan",
				"READING-PLAN-END",
			}, "\n"),
			sentinel: "AUTO-REVIEW-BEGIN",
			want:     "",
		},
		{
			name: "unclosed_or_whitespace_returns_empty",
			raw: strings.Join([]string{
				"READING-PLAN-BEGIN",
				"   ",
				"READING-PLAN-END",
				"AUTO-REVIEW-BEGIN",
			}, "\n"),
			sentinel: "AUTO-REVIEW-BEGIN",
			want:     "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := diff.ExtractReadingPlan(tc.raw, tc.sentinel); got != tc.want {
				t.Fatalf("ExtractReadingPlan() =\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

func TestScopeCheck(t *testing.T) {
	entries := []diff.FileEntry{
		{Path: "src/app.go", Kind: diff.KindSource, Lines: 20},
		{Path: "pkg/unique.go", Kind: diff.KindSource, Lines: 10},
		{Path: "a/util.go", Kind: diff.KindSource, Lines: 12},
		{Path: "b/util.go", Kind: diff.KindTests, Lines: 15},
		{Path: "go.sum", Kind: diff.KindGenerated, Lines: 8},
	}

	fullReview := strings.Join([]string{
		"**No findings.** — ok.",
		"",
		"<details><summary>Read: 3 closely · 1 by names · 1 not read · task #14</summary>",
		"",
		"| how | files |",
		"|---|---|",
		"| closely | `src/app.go`, `unique.go`, `a/util.go` |",
		"| names | `b/util.go` |",
		"| not read | `go.sum` |",
		"</details>",
	}, "\n")

	unchanged, missing := diff.ScopeCheck(fullReview, entries)
	if len(missing) != 0 || unchanged != fullReview {
		t.Fatalf("expected full scope match, got missing=%v\nout:\n%s", missing, unchanged)
	}

	// Duplicate basename `util.go` must not satisfy `a/util.go` and `b/util.go`; missing `go.sum` also flagged.
	partialReview := strings.Join([]string{
		"**No findings.** — ok.",
		"",
		"<details><summary>Read: 2 closely · task #14</summary>",
		"",
		"| how | files |",
		"|---|---|",
		"| closely | `src/app.go`, `unique.go`, `util.go` |",
		"</details>",
	}, "\n")

	updated, missing := diff.ScopeCheck(partialReview, entries)
	wantMissing := []string{"a/util.go", "b/util.go", "go.sum"}
	if !slices.Equal(missing, wantMissing) {
		t.Fatalf("missing = %v, want %v", missing, wantMissing)
	}
	if !strings.Contains(updated, "3 not accounted for</summary>") {
		t.Fatalf("missing count in summary:\n%s", updated)
	}
	if !strings.Contains(updated, "| not accounted for | `a/util.go`, `b/util.go`, `go.sum` |") {
		t.Fatalf("missing not-accounted-for row:\n%s", updated)
	}

	// Review lacking any scope block receives an appended scope block.
	noBlock := "**1 finding.** — bug in `src/app.go`."
	appended, missingNoBlock := diff.ScopeCheck(noBlock, entries[:2])
	if !slices.Equal(missingNoBlock, []string{"src/app.go", "pkg/unique.go"}) {
		t.Fatalf("missingNoBlock = %v", missingNoBlock)
	}
	for _, want := range []string{"Read: scope block missing · not accounted for", "| not accounted for | `src/app.go`, `pkg/unique.go` |"} {
		if !strings.Contains(appended, want) {
			t.Fatalf("appended scope block missing %q:\n%s", want, appended)
		}
	}

	if got, miss := diff.ScopeCheck(noBlock, nil); got != noBlock || len(miss) != 0 {
		t.Fatalf("empty entries changed review: got=%q miss=%v", got, miss)
	}
}

func TestReviewerTimeout(t *testing.T) {
	cases := []struct {
		name     string
		lines    int
		needPlan bool
		base     time.Duration
		planOver int
		want     time.Duration
	}{
		{"small_uses_configured_base", 200, false, 600 * time.Second, 1500, 600 * time.Second},
		{"zero_base_defaults_900s", 100, false, 0, 1500, 900 * time.Second},
		{"plan_needed_doubles_base", 100, true, 600 * time.Second, 1500, 1200 * time.Second},
		{"lines_over_threshold_triggers_plan", 1501, false, 900 * time.Second, 1500, 1800 * time.Second},
		{"large_patch_scales_linearly", 6000, true, 900 * time.Second, 1500, 2250 * time.Second},
		{"huge_patch_capped_at_4x", 20000, true, 900 * time.Second, 1500, 3600 * time.Second},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := diff.ReviewerTimeout(tc.lines, tc.needPlan, tc.base, tc.planOver); got != tc.want {
				t.Fatalf("ReviewerTimeout(%d, %v, %v, %d) = %v, want %v",
					tc.lines, tc.needPlan, tc.base, tc.planOver, got, tc.want)
			}
		})
	}
}
