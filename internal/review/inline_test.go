package review_test

import (
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/diff"
	"github.com/hanzhad/pr-auto-review/internal/review"
)

func sampleInlineDiffMap() diff.DiffMap {
	patch := "diff --git a/src/app.go b/src/app.go\n" +
		"--- a/src/app.go\n" +
		"+++ b/src/app.go\n" +
		"@@ -1,3 +1,5 @@\n" +
		" package app\n" +
		" \n" +
		"+func A() int { return 1 }\n" +
		"+func B() int { return 2 }\n" +
		" // end hunk 1\n" +
		"@@ -20,2 +22,4 @@\n" +
		" func C() {\n" +
		"+\tdoWork()\n" +
		"+\tfinish()\n" +
		" }\n"
	return diff.ParseHunkLines(patch)
}

func TestSplitInlineFindingsSingleAndMultiLine(t *testing.T) {
	dm := sampleInlineDiffMap()
	reviewBody := strings.Join([]string{
		"**2 findings.** — issues in `src/app.go`.",
		"",
		"1. `src/app.go:3` return value ignores error.",
		"   Invariant: callers must inspect errors.",
		"   Test: `TestA` should assert error propagation.",
		"",
		"2. `src/app.go:22-24` missing context cancellation check.",
		"   Invariant: long-running work must honor context.",
		"",
		"<details><summary>Read: 1 closely</summary>",
		"",
		"| how | files |",
		"|---|---|",
		"| closely | `src/app.go` |",
		"</details>",
		"",
		"<details><summary>Reading plan</summary>",
		"",
		"- criteria: #12 -> src/app.go",
		"</details>",
	}, "\n")

	summary, comments := review.SplitInlineFindings(reviewBody, dm)
	if len(comments) != 2 {
		t.Fatalf("len(comments) = %d, want 2: %+v", len(comments), comments)
	}

	c0 := comments[0]
	if c0.Path != "src/app.go" || c0.Line != 3 || c0.Side != "RIGHT" || c0.StartLine != 0 || c0.StartSide != "" {
		t.Fatalf("comment[0] anchor = %+v, want path=src/app.go line=3 side=RIGHT single-line", c0)
	}
	if strings.HasPrefix(strings.TrimSpace(c0.Body), "1. ") {
		t.Errorf("comment[0].Body should strip leading numbering: %q", c0.Body)
	}
	if !strings.Contains(c0.Body, "return value ignores error.") || !strings.Contains(c0.Body, "Invariant: callers must inspect errors.") {
		t.Errorf("comment[0].Body missing expected prose: %q", c0.Body)
	}

	c1 := comments[1]
	if c1.Path != "src/app.go" || c1.StartLine != 22 || c1.StartSide != "RIGHT" || c1.Line != 24 || c1.Side != "RIGHT" {
		t.Fatalf("comment[1] anchor = %+v, want path=src/app.go start=22..24 side=RIGHT", c1)
	}
	if strings.HasPrefix(strings.TrimSpace(c1.Body), "2. ") {
		t.Errorf("comment[1].Body should strip leading numbering: %q", c1.Body)
	}
	if !strings.Contains(c1.Body, "missing context cancellation check.") {
		t.Errorf("comment[1].Body missing expected prose: %q", c1.Body)
	}

	for _, want := range []string{
		"**2 findings.** — issues in `src/app.go`.",
		"inline diff comment",
		"<details><summary>Read: 1 closely</summary>",
		"| closely | `src/app.go` |",
		"<details><summary>Reading plan</summary>",
		"- criteria: #12 -> src/app.go",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q:\n%s", want, summary)
		}
	}
	for _, moved := range []string{"return value ignores error.", "missing context cancellation check."} {
		if strings.Contains(summary, moved) {
			t.Errorf("summary should not duplicate inline finding %q:\n%s", moved, summary)
		}
	}
}

func TestSplitInlineFindingsCrossHunkDowngrade(t *testing.T) {
	dm := sampleInlineDiffMap()
	reviewBody := strings.Join([]string{
		"**1 finding.** — cross-hunk span.",
		"",
		"1. `src/app.go:3-24` state spans two hunks.",
	}, "\n")

	summary, comments := review.SplitInlineFindings(reviewBody, dm)
	if len(comments) != 1 {
		t.Fatalf("len(comments) = %d, want 1", len(comments))
	}
	c := comments[0]
	if c.Path != "src/app.go" || c.Line != 24 || c.Side != "RIGHT" || c.StartLine != 0 || c.StartSide != "" {
		t.Fatalf("cross-hunk comment = %+v, want downgraded single-line at line=24 side=RIGHT", c)
	}
	if !strings.Contains(summary, "**1 finding.** — cross-hunk span.") {
		t.Errorf("summary lost verdict header:\n%s", summary)
	}
}

func TestSplitInlineFindingsOutOfDiffAndUnanchoredStayInSummary(t *testing.T) {
	dm := sampleInlineDiffMap()
	reviewBody := strings.Join([]string{
		"**3 findings.** — mixed anchored, out-of-diff, and PR-level.",
		"",
		"1. `src/app.go:3` inline anchored issue.",
		"2. `src/app.go:99` line outside diff hunks.",
		"3. PR description omits rollback procedure.",
		"",
		"<details><summary>Read: 1 closely</summary>",
		"</details>",
	}, "\n")

	summary, comments := review.SplitInlineFindings(reviewBody, dm)
	if len(comments) != 1 {
		t.Fatalf("len(comments) = %d, want 1: %+v", len(comments), comments)
	}
	if comments[0].Path != "src/app.go" || comments[0].Line != 3 {
		t.Fatalf("unexpected inline comment: %+v", comments[0])
	}
	for _, want := range []string{
		"**3 findings.** — mixed anchored, out-of-diff, and PR-level.",
		"line outside diff hunks.",
		"PR description omits rollback procedure.",
		"<details><summary>Read: 1 closely</summary>",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, "inline anchored issue.") {
		t.Errorf("summary should not contain inline finding:\n%s", summary)
	}
}

func TestSplitInlineFindingsIgnoresNumberedLinesInsideCodeFences(t *testing.T) {
	dm := sampleInlineDiffMap()
	reviewBody := strings.Join([]string{
		"**1 finding.** — example inside code fence.",
		"",
		"1. `src/app.go:3` handle parse errors:",
		"   ```markdown",
		"   1. `src/app.go:4` this numbered line is inside a code block",
		"   2. another fenced list item",
		"   ```",
		"   Keep the error return explicit.",
	}, "\n")

	_, comments := review.SplitInlineFindings(reviewBody, dm)
	if len(comments) != 1 {
		t.Fatalf("len(comments) = %d, want 1 (code fence must not split items): %+v", len(comments), comments)
	}
	if !strings.Contains(comments[0].Body, "this numbered line is inside a code block") ||
		!strings.Contains(comments[0].Body, "Keep the error return explicit.") {
		t.Errorf("comment body truncated at fenced code block:\n%s", comments[0].Body)
	}
}

func TestSplitInlineFindingsUnchangedWhenNoMatches(t *testing.T) {
	dm := sampleInlineDiffMap()
	reviewBody := strings.Join([]string{
		"**2 findings.** — no valid diff anchors.",
		"",
		"1. `src/other.go:10` file not in diff.",
		"2. PR title does not mention ticket.",
	}, "\n")

	summary, comments := review.SplitInlineFindings(reviewBody, dm)
	if len(comments) != 0 {
		t.Fatalf("len(comments) = %d, want 0: %+v", len(comments), comments)
	}
	if summary != reviewBody {
		t.Fatalf("summary changed when zero inline comments matched:\ngot:\n%s\nwant:\n%s", summary, reviewBody)
	}
}
