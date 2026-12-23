package prompt

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	assets "github.com/hanzhad/pr-auto-review"
)

// Sentinel separates reviewer preamble from the published review body.
const Sentinel = "AUTO-REVIEW-BEGIN"

// Options holds placeholder values and conditional sections for prompt rendering.
type Options struct {
	Sentinel    string
	PR          string
	DiffPath    string
	MetaPath    string
	HistoryPath string
	ReadingPlan bool
	ReadingOver bool
	ReReview    bool
}

// Render loads prompt/<name>.md (from AUTO_REVIEW_PROMPT_DIR when set, else embedded assets)
// and substitutes {{sentinel}}, {{pr}}, {{diff}}, {{meta}}, and {{history}}.
func Render(name string, opts Options) (string, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid prompt template name: %q", name)
	}
	var (
		data []byte
		err  error
	)
	if dir := strings.TrimSpace(os.Getenv("AUTO_REVIEW_PROMPT_DIR")); dir != "" {
		data, err = os.ReadFile(filepath.Join(dir, name+".md"))
	} else {
		data, err = fs.ReadFile(assets.PromptFS, "prompt/"+name+".md")
	}
	if err != nil {
		return "", fmt.Errorf("load prompt %s: %w", name, err)
	}

	sentinel := opts.Sentinel
	if sentinel == "" {
		sentinel = Sentinel
	}
	text := strings.TrimRight(string(data), "\n")
	replacer := strings.NewReplacer(
		"{{sentinel}}", sentinel,
		"{{pr}}", opts.PR,
		"{{diff}}", opts.DiffPath,
		"{{meta}}", opts.MetaPath,
		"{{history}}", opts.HistoryPath,
	)
	return replacer.Replace(text), nil
}

// RenderGuidance renders guidance.md, reading.md, and optional plan, budget, and history sections.
func RenderGuidance(opts Options) (string, error) {
	parts := make([]string, 0, 5)
	for _, name := range []string{"guidance", "reading"} {
		part, err := Render(name, opts)
		if err != nil {
			return "", err
		}
		parts = append(parts, part)
	}
	if opts.ReadingPlan {
		planPart, err := Render("plan", opts)
		if err != nil {
			return "", err
		}
		parts = append(parts, planPart)
		if opts.ReadingOver {
			budgetPart, err := Render("budget", opts)
			if err != nil {
				return "", err
			}
			parts = append(parts, budgetPart)
		}
	}
	if opts.HistoryPath != "" {
		historyPart, err := Render("history", opts)
		if err != nil {
			return "", err
		}
		parts = append(parts, historyPart)
	}
	if opts.ReReview {
		reReviewPart, err := Render("rereview", opts)
		if err != nil {
			return "", err
		}
		parts = append(parts, reReviewPart)
	}
	return strings.Join(parts, "\n\n"), nil
}

// RenderTask renders task.md with placeholder substitutions.
func RenderTask(opts Options) (string, error) {
	return Render("task", opts)
}

// FormatReviewFooter returns the human-readable v2 review footer.
func FormatReviewFooter(sha string) string {
	if sha == "" {
		return "\n\n---\n_Automated review._\n"
	}
	short := sha
	if len(short) > 7 {
		short = short[:7]
	}
	return "\n\n---\n_Automated review._ • Commit: " + short + "\n"
}

// FormatReview appends the visible automated review footer to body.
func FormatReview(body, sha string) string {
	footer := FormatReviewFooter(sha)
	if body == "" {
		return strings.TrimPrefix(footer, "\n\n")
	}
	return strings.TrimRight(body, "\n") + footer
}

// IsAutomatedReview reports whether text contains an automated review footer.
func IsAutomatedReview(text string) bool {
	if text == "" {
		return false
	}
	return strings.Contains(text, "_Automated review._") ||
		strings.Contains(text, "Automated review. Not an approval.")
}
