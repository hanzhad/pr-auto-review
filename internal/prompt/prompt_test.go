package prompt_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func TestRenderReReviewGuidance(t *testing.T) {
	baseOpts := prompt.Options{
		DiffPath:    "/tmp/pr.diff",
		MetaPath:    "/tmp/pr.md",
		HistoryPath: ".auto-review-history.md",
		ReReview:    false,
	}
	withoutReReview, err := prompt.RenderGuidance(baseOpts)
	if err != nil {
		t.Fatalf("RenderGuidance(ReReview=false): %v", err)
	}

	reReviewOpts := baseOpts
	reReviewOpts.ReReview = true
	withReReview, err := prompt.RenderGuidance(reReviewOpts)
	if err != nil {
		t.Fatalf("RenderGuidance(ReReview=true): %v", err)
	}

	if withReReview == withoutReReview {
		t.Fatal("RenderGuidance(ReReview=true) did not add re-review dispute-verification guidance")
	}
	if !strings.Contains(withReReview, withoutReReview) {
		t.Fatal("RenderGuidance(ReReview=true) did not preserve base guidance content")
	}
	added := strings.ToLower(strings.TrimPrefix(withReReview, withoutReReview))
	for _, want := range []string{"disput", "verify", "code"} {
		if !strings.Contains(added, want) {
			t.Errorf("re-review guidance missing %q:\n%s", want, added)
		}
	}
	if strings.Contains(strings.ToLower(withoutReReview), "disput") {
		t.Errorf("RenderGuidance(ReReview=false) unexpectedly included dispute guidance:\n%s", withoutReReview)
	}

	// Verify AUTO_REVIEW_PROMPT_DIR override loads rereview.md only when ReReview is true.
	dir := t.TempDir()
	files := map[string]string{
		"guidance.md": "BASE {{sentinel}}\n",
		"reading.md":  "READ\n",
		"history.md":  "HIST {{history}}\n",
		"rereview.md": "DISPUTE CHECK {{history}}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	t.Setenv("AUTO_REVIEW_PROMPT_DIR", dir)

	overrideOff, err := prompt.RenderGuidance(baseOpts)
	if err != nil {
		t.Fatalf("RenderGuidance override off: %v", err)
	}
	if strings.Contains(overrideOff, "DISPUTE CHECK") {
		t.Fatalf("override off included rereview.md: %q", overrideOff)
	}
	overrideOn, err := prompt.RenderGuidance(reReviewOpts)
	if err != nil {
		t.Fatalf("RenderGuidance override on: %v", err)
	}
	if !strings.Contains(overrideOn, "DISPUTE CHECK .auto-review-history.md") {
		t.Fatalf("override on missing rereview.md output: %q", overrideOn)
	}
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
