package prompt_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
)

func TestRenderGoldenParity(t *testing.T) {
	if prompt.Sentinel != "AUTO-REVIEW-BEGIN" {
		t.Fatalf("prompt.Sentinel = %q, want %q", prompt.Sentinel, "AUTO-REVIEW-BEGIN")
	}

	cases := []struct {
		name        string
		goldenFile  string
		historyPath string
		sentinel    string
	}{
		{
			name:        "empty",
			goldenFile:  "empty.golden",
			historyPath: "",
			sentinel:    prompt.Sentinel,
		},
		{
			name:        "history",
			goldenFile:  "history.golden",
			historyPath: "@HISTORY@",
			sentinel:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			goldenPath := filepath.Join("..", "..", "tests", "fixtures", "auto-review-prompt", tc.goldenFile)
			wantBytes, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("read golden fixture %s: %v", goldenPath, err)
			}

			opts := prompt.Options{
				Sentinel:    tc.sentinel,
				PR:          "42",
				DiffPath:    "/tmp/gold/pr.diff",
				MetaPath:    "/tmp/gold/pr.md",
				HistoryPath: tc.historyPath,
			}

			guidance, err := prompt.RenderGuidance(opts)
			if err != nil {
				t.Fatalf("RenderGuidance: %v", err)
			}
			task, err := prompt.RenderTask(opts)
			if err != nil {
				t.Fatalf("RenderTask: %v", err)
			}

			got := guidance + "\n=====TASK=====\n" + task
			want := string(wantBytes)
			if got != want {
				t.Fatalf("golden mismatch for %s:\n--- got (%d bytes)\n--- want (%d bytes)\nfirst diff at:\n%s",
					tc.goldenFile, len(got), len(want), firstDiffContext(want, got))
			}

			if strings.Contains(got, "{{") {
				t.Fatalf("unresolved placeholder remained in rendered %s prompt", tc.name)
			}
		})
	}
}

func TestRenderSpecialCharsAndConditions(t *testing.T) {
	specialTask, err := prompt.RenderTask(prompt.Options{
		PR:       "a&b",
		DiffPath: `/tmp/x\y`,
		MetaPath: "/tmp/m&n",
	})
	if err != nil {
		t.Fatalf("RenderTask special chars: %v", err)
	}
	for _, wantSub := range []string{"#a&b", `/tmp/x\y`, "/tmp/m&n"} {
		if !strings.Contains(specialTask, wantSub) {
			t.Errorf("RenderTask altered special value; missing %q", wantSub)
		}
	}

	condCases := []struct {
		name       string
		plan       bool
		over       bool
		wantPlan   bool
		wantBudget bool
	}{
		{name: "default", plan: false, over: false, wantPlan: false, wantBudget: false},
		{name: "plan_only", plan: true, over: false, wantPlan: true, wantBudget: false},
		{name: "plan_and_budget", plan: true, over: true, wantPlan: true, wantBudget: true},
		{name: "over_without_plan", plan: false, over: true, wantPlan: false, wantBudget: false},
	}

	for _, tc := range condCases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := prompt.RenderGuidance(prompt.Options{
				DiffPath:    "/tmp/pr.diff",
				MetaPath:    "/tmp/pr.md",
				ReadingPlan: tc.plan,
				ReadingOver: tc.over,
			})
			if err != nil {
				t.Fatalf("RenderGuidance: %v", err)
			}
			hasPlan := strings.Contains(out, "READING-PLAN-BEGIN")
			hasBudget := strings.Contains(out, "over the read budget")
			if hasPlan != tc.wantPlan {
				t.Errorf("hasPlan = %v, want %v", hasPlan, tc.wantPlan)
			}
			if hasBudget != tc.wantBudget {
				t.Errorf("hasBudget = %v, want %v", hasBudget, tc.wantBudget)
			}
		})
	}
}

func TestRenderPromptDirOverride(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"guidance.md": "START {{sentinel}} meta={{meta}} diff={{diff}}\n",
		"reading.md":  "READ RULES\n",
		"task.md":     "TASK #{{pr}} {{diff}} {{meta}} {{sentinel}}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	t.Setenv("AUTO_REVIEW_PROMPT_DIR", dir)

	opts := prompt.Options{
		PR:       "17",
		DiffPath: "/tmp/d.patch",
		MetaPath: "/tmp/m.md",
	}

	guidance, err := prompt.RenderGuidance(opts)
	if err != nil {
		t.Fatalf("RenderGuidance override: %v", err)
	}
	wantGuidance := "START AUTO-REVIEW-BEGIN meta=/tmp/m.md diff=/tmp/d.patch\n\nREAD RULES"
	if guidance != wantGuidance {
		t.Fatalf("guidance = %q, want %q", guidance, wantGuidance)
	}

	task, err := prompt.RenderTask(opts)
	if err != nil {
		t.Fatalf("RenderTask override: %v", err)
	}
	wantTask := "TASK #17 /tmp/d.patch /tmp/m.md AUTO-REVIEW-BEGIN"
	if task != wantTask {
		t.Fatalf("task = %q, want %q", task, wantTask)
	}

	if _, err := prompt.Render("guidance", opts); err != nil {
		t.Fatalf("Render(guidance): %v", err)
	}
	if _, err := prompt.Render("nonexistent", opts); err == nil {
		t.Fatal("expected error for missing template in AUTO_REVIEW_PROMPT_DIR")
	}

	t.Setenv("AUTO_REVIEW_PROMPT_DIR", t.TempDir())
	if _, err := prompt.RenderGuidance(opts); err == nil {
		t.Fatal("expected error when AUTO_REVIEW_PROMPT_DIR lacks guidance.md")
	}
}

func TestMachineMarkAndLegacyRecognition(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	const ts int64 = 1797465600

	verdictCases := []struct {
		name        string
		verdict     model.Verdict
		wantVerdict string
		wantCount   int
	}{
		{
			name:        "clean",
			verdict:     model.Verdict{Kind: model.VerdictClean, Findings: 0},
			wantVerdict: "clean",
			wantCount:   0,
		},
		{
			name:        "skipped_low_risk",
			verdict:     model.Verdict{Kind: model.VerdictSkippedLowRisk, Findings: 0},
			wantVerdict: "clean",
			wantCount:   0,
		},
		{
			name:        "skipped_generated",
			verdict:     model.Verdict{Kind: model.VerdictSkippedGenerated, Findings: 0},
			wantVerdict: "clean",
			wantCount:   0,
		},
		{
			name:        "findings",
			verdict:     model.Verdict{Kind: model.VerdictFindings, Findings: 3},
			wantVerdict: "findings",
			wantCount:   3,
		},
		{
			name:        "malformed",
			verdict:     model.Verdict{Kind: model.VerdictMalformed, Findings: 0},
			wantVerdict: "malformed",
			wantCount:   0,
		},
	}

	for _, tc := range verdictCases {
		t.Run(tc.name, func(t *testing.T) {
			mark := prompt.MachineMark(sha, tc.verdict, ts)
			if mark.Version != 1 || mark.Tool != "auto-review" || mark.SHA != sha {
				t.Fatalf("unexpected mark header fields: %+v", mark)
			}
			if mark.Verdict != tc.wantVerdict || mark.Findings != tc.wantCount || mark.TS != ts {
				t.Fatalf("got mark %+v, want verdict=%q findings=%d ts=%d", mark, tc.wantVerdict, tc.wantCount, ts)
			}

			formatted, err := prompt.FormatMachineMark(mark)
			if err != nil {
				t.Fatalf("FormatMachineMark: %v", err)
			}
			if !strings.HasPrefix(formatted, "<!-- auto-review: ") || !strings.HasSuffix(formatted, " -->") {
				t.Fatalf("unexpected machine mark envelope: %q", formatted)
			}
			if !strings.Contains(formatted, `"verdict":"`+tc.wantVerdict+`"`) {
				t.Fatalf("formatted mark %q missing verdict %q", formatted, tc.wantVerdict)
			}

			parsed, err := prompt.ParseMachineMark(formatted)
			if err != nil {
				t.Fatalf("ParseMachineMark(%q): %v", formatted, err)
			}
			if parsed != mark {
				t.Fatalf("parsed mark = %+v, want %+v", parsed, mark)
			}
		})
	}

	reviewBody, err := prompt.FormatReviewWithMark("**No findings.** — clean change.", sha, model.Verdict{Kind: model.VerdictClean}, ts)
	if err != nil {
		t.Fatalf("FormatReviewWithMark: %v", err)
	}
	wantFooter := "\n\n---\n_Automated review._ • Commit: 0123456\n"
	if !strings.Contains(reviewBody, wantFooter) {
		t.Fatalf("formatted review missing v2 footer %q:\n%s", wantFooter, reviewBody)
	}
	parsedFromBody, err := prompt.ParseMachineMark(reviewBody)
	if err != nil {
		t.Fatalf("ParseMachineMark(reviewBody): %v", err)
	}
	if parsedFromBody.SHA != sha || parsedFromBody.Verdict != "clean" {
		t.Fatalf("unexpected mark parsed from full body: %+v", parsedFromBody)
	}

	if got := prompt.FormatReviewFooter(""); got != "\n\n---\n_Automated review._\n" {
		t.Fatalf("FormatReviewFooter(\"\") = %q", got)
	}

	spacedMark := "prose\n<!--   auto-review:   {\"v\":1,\"tool\":\"auto-review\",\"sha\":\"abc1234\",\"verdict\":\"clean\",\"findings\":0,\"ts\":1797465600}   -->\n"
	if parsed, err := prompt.ParseMachineMark(spacedMark); err != nil || parsed.SHA != "abc1234" {
		t.Fatalf("ParseMachineMark spaced comment failed: parsed=%+v err=%v", parsed, err)
	}

	for _, bad := range []string{"", "LGTM!", "<!-- auto-review: {broken json} -->", "<!-- auto-review: [] -->"} {
		if _, err := prompt.ParseMachineMark(bad); err == nil {
			t.Errorf("ParseMachineMark(%q) expected error, got nil", bad)
		}
	}

	autoCases := []struct {
		name string
		text string
		want bool
	}{
		{name: "full_v2_review", text: reviewBody, want: true},
		{name: "spaced_mark", text: spacedMark, want: true},
		{name: "legacy_exact", text: "Automated review. Not an approval.", want: true},
		{name: "legacy_footer", text: "Review body\n\n---\n_Automated review. Not an approval._ • Commit: 0123456\n", want: true},
		{name: "v2_footer_only", text: "Review body\n\n---\n_Automated review._ • Commit: 0123456\n", want: true},
		{name: "human_lgtm", text: "LGTM! Approved.", want: false},
		{name: "ci_bot", text: "ci/check: passed on commit 0123456", want: false},
		{name: "broken_mark", text: "<!-- auto-review: {broken json} -->", want: false},
		{name: "empty", text: "", want: false},
	}

	for _, tc := range autoCases {
		t.Run("is_automated/"+tc.name, func(t *testing.T) {
			if got := prompt.IsAutomatedReview(tc.text); got != tc.want {
				t.Errorf("IsAutomatedReview(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

func TestMachineMarkNonBlocking(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const ts int64 = 1797465600

	cases := []struct {
		name            string
		verdict         model.Verdict
		wantVerdict     string
		wantCount       int
		wantNonBlocking bool
	}{
		{
			name:            "findings_non_blocking",
			verdict:         model.Verdict{Kind: model.VerdictFindings, Findings: 2, NonBlocking: true},
			wantVerdict:     "findings",
			wantCount:       2,
			wantNonBlocking: true,
		},
		{
			name:            "findings_blocking",
			verdict:         model.Verdict{Kind: model.VerdictFindings, Findings: 2, NonBlocking: false},
			wantVerdict:     "findings",
			wantCount:       2,
			wantNonBlocking: false,
		},
		{
			name:            "clean_ignores_non_blocking",
			verdict:         model.Verdict{Kind: model.VerdictClean, Findings: 0, NonBlocking: true},
			wantVerdict:     "clean",
			wantCount:       0,
			wantNonBlocking: false,
		},
		{
			name:            "skipped_low_risk_ignores_non_blocking",
			verdict:         model.Verdict{Kind: model.VerdictSkippedLowRisk, Findings: 0, NonBlocking: true},
			wantVerdict:     "clean",
			wantCount:       0,
			wantNonBlocking: false,
		},
		{
			name:            "skipped_generated_ignores_non_blocking",
			verdict:         model.Verdict{Kind: model.VerdictSkippedGenerated, Findings: 0, NonBlocking: true},
			wantVerdict:     "clean",
			wantCount:       0,
			wantNonBlocking: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mark := prompt.MachineMark(sha, tc.verdict, ts)
			if mark.Verdict != tc.wantVerdict || mark.Findings != tc.wantCount || mark.NonBlocking != tc.wantNonBlocking {
				t.Fatalf("MachineMark = %+v, want verdict=%q findings=%d non_blocking=%v",
					mark, tc.wantVerdict, tc.wantCount, tc.wantNonBlocking)
			}

			formatted, err := prompt.FormatMachineMark(mark)
			if err != nil {
				t.Fatalf("FormatMachineMark: %v", err)
			}
			hasNonBlocking := strings.Contains(formatted, `"non_blocking":true`)
			hasAnyNonBlockingKey := strings.Contains(formatted, `"non_blocking"`)
			if tc.wantNonBlocking {
				if !hasNonBlocking {
					t.Fatalf("FormatMachineMark(%+v) = %q, want \"non_blocking\":true", mark, formatted)
				}
			} else if hasAnyNonBlockingKey {
				t.Fatalf("FormatMachineMark(%+v) = %q, must omit non_blocking", mark, formatted)
			}

			parsed, err := prompt.ParseMachineMark(formatted)
			if err != nil {
				t.Fatalf("ParseMachineMark(%q): %v", formatted, err)
			}
			if parsed != mark || parsed.NonBlocking != tc.wantNonBlocking {
				t.Fatalf("ParseMachineMark = %+v, want %+v", parsed, mark)
			}

			body, err := prompt.FormatReviewWithMark("review body", sha, tc.verdict, ts)
			if err != nil {
				t.Fatalf("FormatReviewWithMark: %v", err)
			}
			if tc.wantNonBlocking != strings.Contains(body, `"non_blocking":true`) {
				t.Fatalf("FormatReviewWithMark body non_blocking presence mismatch:\n%s", body)
			}
			if !tc.wantNonBlocking && strings.Contains(body, `"non_blocking"`) {
				t.Fatalf("FormatReviewWithMark body must omit non_blocking:\n%s", body)
			}
			parsedBody, err := prompt.ParseMachineMark(body)
			if err != nil {
				t.Fatalf("ParseMachineMark(body): %v", err)
			}
			if parsedBody != mark {
				t.Fatalf("ParseMachineMark(body) = %+v, want %+v", parsedBody, mark)
			}
		})
	}
}

func TestMachineMarkTreePatchIDAndBase(t *testing.T) {
	const (
		sha     = "0123456789abcdef0123456789abcdef01234567"
		treeSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		patchID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		ts      = int64(1797465600)
	)

	t.Run("valid_options_round_trip", func(t *testing.T) {
		v := model.Verdict{Kind: model.VerdictClean}
		mark := prompt.MachineMark(sha, v, ts,
			prompt.WithTree(treeSHA),
			prompt.WithPatchID(patchID),
			prompt.WithBase("main"),
		)
		if mark.Tree != treeSHA || mark.PatchID != patchID || mark.Base != "main" {
			t.Fatalf("MachineMark = %+v, want tree=%q patch_id=%q base=%q", mark, treeSHA, patchID, "main")
		}

		formatted, err := prompt.FormatMachineMark(mark)
		if err != nil {
			t.Fatalf("FormatMachineMark: %v", err)
		}
		for _, want := range []string{`"tree":"` + treeSHA + `"`, `"patch_id":"` + patchID + `"`, `"base":"main"`} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("FormatMachineMark = %q, missing %s", formatted, want)
			}
		}

		parsed, err := prompt.ParseMachineMark(formatted)
		if err != nil {
			t.Fatalf("ParseMachineMark: %v", err)
		}
		if parsed != mark {
			t.Fatalf("ParseMachineMark = %+v, want %+v", parsed, mark)
		}

		body, err := prompt.FormatReviewWithMark("**No findings.**", sha, v, ts,
			prompt.WithTree(treeSHA),
			prompt.WithPatchID(patchID),
			prompt.WithBase("main"),
		)
		if err != nil {
			t.Fatalf("FormatReviewWithMark: %v", err)
		}
		parsedBody, err := prompt.ParseMachineMark(body)
		if err != nil {
			t.Fatalf("ParseMachineMark(body): %v", err)
		}
		if parsedBody != mark {
			t.Fatalf("ParseMachineMark(body) = %+v, want %+v", parsedBody, mark)
		}
	})

	t.Run("invalid_or_empty_options_omitted", func(t *testing.T) {
		v := model.Verdict{Kind: model.VerdictClean}
		cases := []struct {
			name string
			opts []prompt.MarkOption
		}{
			{"empty", []prompt.MarkOption{prompt.WithTree(""), prompt.WithPatchID(""), prompt.WithBase("")}},
			{"whitespace_base", []prompt.MarkOption{prompt.WithBase("   \t\n")}},
			{"short_hex", []prompt.MarkOption{prompt.WithTree("abc123"), prompt.WithPatchID("deadbeef")}},
			{"non_hex_40", []prompt.MarkOption{prompt.WithTree(strings.Repeat("z", 40)), prompt.WithPatchID(strings.Repeat("g", 40))}},
			{"too_long_41", []prompt.MarkOption{prompt.WithTree(treeSHA + "0"), prompt.WithPatchID(patchID + "1")}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mark := prompt.MachineMark(sha, v, ts, tc.opts...)
				if mark.Tree != "" || mark.PatchID != "" || mark.Base != "" {
					t.Fatalf("expected invalid/empty options omitted, got %+v", mark)
				}
				formatted, err := prompt.FormatMachineMark(mark)
				if err != nil {
					t.Fatalf("FormatMachineMark: %v", err)
				}
				for _, forbidden := range []string{`"tree"`, `"patch_id"`, `"base"`} {
					if strings.Contains(formatted, forbidden) {
						t.Fatalf("FormatMachineMark(%s) = %q, must omit %s", tc.name, formatted, forbidden)
					}
				}
			})
		}
	})

	t.Run("backward_compatible_v1_json_when_omitted", func(t *testing.T) {
		mark := prompt.MachineMark(sha, model.Verdict{Kind: model.VerdictClean}, ts)
		formatted, err := prompt.FormatMachineMark(mark)
		if err != nil {
			t.Fatalf("FormatMachineMark: %v", err)
		}
		want := `<!-- auto-review: {"v":1,"tool":"auto-review","sha":"` + sha + `","verdict":"clean","findings":0,"ts":1797465600} -->`
		if formatted != want {
			t.Fatalf("FormatMachineMark = %q, want exact v1 JSON %q", formatted, want)
		}
	})

	t.Run("coexists_with_non_blocking", func(t *testing.T) {
		v := model.Verdict{Kind: model.VerdictFindings, Findings: 2, NonBlocking: true}
		body, err := prompt.FormatReviewWithMark("**2 non-blocking findings.**", sha, v, ts,
			prompt.WithTree(treeSHA),
			prompt.WithPatchID(patchID),
			prompt.WithBase("release/v2"),
		)
		if err != nil {
			t.Fatalf("FormatReviewWithMark: %v", err)
		}
		for _, want := range []string{`"non_blocking":true`, `"tree":"` + treeSHA + `"`, `"patch_id":"` + patchID + `"`, `"base":"release/v2"`} {
			if !strings.Contains(body, want) {
				t.Fatalf("body missing %s:\n%s", want, body)
			}
		}
		parsed, err := prompt.ParseMachineMark(body)
		if err != nil {
			t.Fatalf("ParseMachineMark: %v", err)
		}
		if !parsed.NonBlocking || parsed.Verdict != "findings" || parsed.Findings != 2 ||
			parsed.Tree != treeSHA || parsed.PatchID != patchID || parsed.Base != "release/v2" {
			t.Fatalf("unexpected parsed mark: %+v", parsed)
		}
	})
}

func firstDiffContext(want, got string) string {
	wantLines := strings.Split(want, "\n")
	gotLines := strings.Split(got, "\n")
	limit := len(wantLines)
	if len(gotLines) < limit {
		limit = len(gotLines)
	}
	for i := 0; i < limit; i++ {
		if wantLines[i] != gotLines[i] {
			return "line " + itoa(i+1) + "\nwant: " + wantLines[i] + "\ngot:  " + gotLines[i]
		}
	}
	return "line count differs: want " + itoa(len(wantLines)) + ", got " + itoa(len(gotLines))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
