package cli

import (
	"fmt"
	"io"
	"strings"

	assets "github.com/hanzhad/pr-auto-review"
	"github.com/hanzhad/pr-auto-review/internal/diff"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
)

// RunProbe verifies prompt rendering, sandbox profile availability, and diff classification.
func RunProbe(args []string, stdout, stderr io.Writer) int {
	wantJSON := HasJSONFlag(args)
	if err := EnsureOnlyJSONFlag(args); err != nil {
		return Fail(wantJSON, stdout, stderr, err.Error())
	}
	promptCount, err := probePrompts()
	if err != nil {
		return Fail(wantJSON, stdout, stderr, err.Error())
	}
	profileBytes := len(assets.SandboxProfile)
	if strings.TrimSpace(string(assets.SandboxProfile)) == "" {
		return Fail(wantJSON, stdout, stderr, "embedded sandbox profile is empty")
	}
	diffOK, err := probeDiff()
	if err != nil {
		return Fail(wantJSON, stdout, stderr, err.Error())
	}
	if wantJSON {
		WriteJSON(stdout, map[string]any{"ok": true, "prompts": promptCount, "sandbox_profile_bytes": profileBytes, "diff_ok": diffOK})
	} else {
		fmt.Fprintf(stdout, "probe ok: prompts=%d sandbox_profile_bytes=%d diff=ok\n", promptCount, profileBytes)
	}
	return 0
}

func probePrompts() (int, error) {
	templates := []string{"guidance", "reading", "plan", "budget", "history", "task"}
	opts := prompt.Options{
		Sentinel: prompt.Sentinel, PR: "1", DiffPath: "pr.diff", MetaPath: "pr.md",
		HistoryPath: "history.md", ReadingPlan: true, ReadingOver: true,
	}
	for _, name := range templates {
		s, err := prompt.Render(name, opts)
		if err != nil || strings.TrimSpace(s) == "" {
			return 0, fmt.Errorf("prompt %s invalid: %v", name, err)
		}
	}
	g, errG := prompt.RenderGuidance(opts)
	t, errT := prompt.RenderTask(opts)
	if errG != nil || errT != nil || strings.TrimSpace(g) == "" || strings.TrimSpace(t) == "" {
		return 0, fmt.Errorf("guidance/task render failed: %v / %v", errG, errT)
	}
	const sha = "0123456789abcdef0123456789abcdef01234567"
	v := model.Verdict{Kind: model.VerdictClean}
	mark := prompt.MachineMark(sha, v, 1)
	_, errM := prompt.FormatMachineMark(mark)
	body, errB := prompt.FormatReviewWithMark("probe", sha, v, 1)
	parsed, errP := prompt.ParseMachineMark(body)
	if errM != nil || errB != nil || errP != nil || parsed.SHA != sha || !prompt.IsAutomatedReview(body) || prompt.FormatReviewFooter("") == "" {
		return 0, fmt.Errorf("machine mark self-check failed")
	}
	return len(templates), nil
}

func probeDiff() (bool, error) {
	const patch = "diff --git a/src/app.go b/src/app.go\n--- a/src/app.go\n+++ b/src/app.go\n@@ -1 +1 @@\n+package main\n" +
		"diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n+example.com/mod v1.0.0 h1:abc\n"
	stripped, dropped := diff.StripGenerated(patch, nil)
	entries := diff.ClassifyPaths(stripped, nil, dropped)
	tokens := diff.CloseReadEstimate(entries)
	needPlan, overBudget := diff.PlanNeeded(entries[0].Lines, len(entries), tokens, 1500, 40, 150000)
	if len(dropped) != 1 || len(entries) != 2 || entries[0].Kind != diff.KindSource ||
		entries[1].Kind != diff.KindGenerated || tokens <= 0 || needPlan || overBudget {
		return false, fmt.Errorf("diff self-check failed")
	}
	return true, nil
}
