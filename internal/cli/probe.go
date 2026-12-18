package cli

import (
	"encoding/json"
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
	wantJSON := false
	for _, arg := range args {
		if arg == "--json" {
			wantJSON = true
		}
	}
	for _, arg := range args {
		if arg != "--json" {
			return failProbe(wantJSON, stdout, stderr, fmt.Sprintf("unexpected argument: %s", arg))
		}
	}

	promptCount, err := probePrompts()
	if err != nil {
		return failProbe(wantJSON, stdout, stderr, err.Error())
	}
	profileBytes := len(assets.SandboxProfile)
	if len(strings.TrimSpace(string(assets.SandboxProfile))) == 0 {
		return failProbe(wantJSON, stdout, stderr, "embedded sandbox profile is empty")
	}
	diffOK, err := probeDiff()
	if err != nil {
		return failProbe(wantJSON, stdout, stderr, err.Error())
	}

	if wantJSON {
		writeProbeJSON(stdout, map[string]any{
			"ok":                    true,
			"prompts":               promptCount,
			"sandbox_profile_bytes": profileBytes,
			"diff_ok":               diffOK,
		})
	} else {
		fmt.Fprintf(stdout, "probe ok: prompts=%d sandbox_profile_bytes=%d diff=ok\n", promptCount, profileBytes)
	}
	return 0
}

func probePrompts() (int, error) {
	templates := []string{"guidance", "reading", "plan", "budget", "history", "task"}
	opts := prompt.Options{
		Sentinel:    prompt.Sentinel,
		PR:          "1",
		DiffPath:    "pr.diff",
		MetaPath:    "pr.md",
		HistoryPath: "history.md",
		ReadingPlan: true,
		ReadingOver: true,
	}
	for _, name := range templates {
		rendered, err := prompt.Render(name, opts)
		if err != nil {
			return 0, err
		}
		if strings.TrimSpace(rendered) == "" {
			return 0, fmt.Errorf("prompt %s rendered empty", name)
		}
	}
	guidance, err := prompt.RenderGuidance(opts)
	if err != nil {
		return 0, err
	}
	task, err := prompt.RenderTask(opts)
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(guidance) == "" || strings.TrimSpace(task) == "" {
		return 0, fmt.Errorf("rendered guidance or task is empty")
	}

	const sampleSHA = "0123456789abcdef0123456789abcdef01234567"
	verdict := model.Verdict{Kind: model.VerdictClean}
	mark := prompt.MachineMark(sampleSHA, verdict, 1)
	if _, err := prompt.FormatMachineMark(mark); err != nil {
		return 0, err
	}
	if prompt.FormatReviewFooter("") == "" {
		return 0, fmt.Errorf("empty review footer")
	}
	reviewBody, err := prompt.FormatReviewWithMark("probe", sampleSHA, verdict, 1)
	if err != nil {
		return 0, err
	}
	parsed, err := prompt.ParseMachineMark(reviewBody)
	if err != nil || parsed.SHA != sampleSHA || !prompt.IsAutomatedReview(reviewBody) {
		return 0, fmt.Errorf("machine mark self-check failed")
	}
	return len(templates), nil
}

func probeDiff() (bool, error) {
	const samplePatch = "diff --git a/src/app.go b/src/app.go\n--- a/src/app.go\n+++ b/src/app.go\n@@ -1 +1 @@\n+package main\n" +
		"diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n+example.com/mod v1.0.0 h1:abc\n"
	stripped, dropped := diff.StripGenerated(samplePatch, nil)
	if len(dropped) != 1 {
		return false, fmt.Errorf("diff strip self-check: got %d dropped, want 1", len(dropped))
	}
	entries := diff.ClassifyPaths(stripped, nil, dropped)
	if len(entries) != 2 || entries[0].Kind != diff.KindSource || entries[1].Kind != diff.KindGenerated {
		return false, fmt.Errorf("diff classify self-check failed: %+v", entries)
	}
	tokens := diff.CloseReadEstimate(entries)
	needPlan, overBudget := diff.PlanNeeded(entries[0].Lines, len(entries), tokens, 1500, 40, 150000)
	if tokens <= 0 || needPlan || overBudget {
		return false, fmt.Errorf("diff budget self-check failed: tokens=%d needPlan=%v overBudget=%v", tokens, needPlan, overBudget)
	}
	return true, nil
}

func failProbe(wantJSON bool, stdout, stderr io.Writer, msg string) int {
	if wantJSON {
		writeProbeJSON(stdout, map[string]any{
			"ok":    false,
			"error": msg,
		})
	} else {
		fmt.Fprintf(stderr, "error: %s\n", msg)
	}
	return 1
}

func writeProbeJSON(w io.Writer, payload any) {
	enc := json.NewEncoder(w)
	_ = enc.Encode(payload)
}
