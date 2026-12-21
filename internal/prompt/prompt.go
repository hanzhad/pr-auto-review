package prompt

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	assets "github.com/hanzhad/pr-auto-review"
	"github.com/hanzhad/pr-auto-review/internal/model"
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
}

var machineMarkRe = regexp.MustCompile(`(?s)<!--\s*auto-review:\s*(.*?)\s*-->`)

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
	return strings.Join(parts, "\n\n"), nil
}

// RenderTask renders task.md with placeholder substitutions.
func RenderTask(opts Options) (string, error) {
	return Render("task", opts)
}

// MarkOption configures optional metadata fields on a MachineMark.
type MarkOption func(*model.MachineMark)

func isHex40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// WithTree sets the commit tree SHA when tree is a valid 40-hex string.
func WithTree(tree string) MarkOption {
	return func(m *model.MachineMark) {
		if isHex40(tree) {
			m.Tree = strings.ToLower(tree)
		}
	}
}

// WithPatchID sets the stable patch ID when patchID is a valid 40-hex string.
func WithPatchID(patchID string) MarkOption {
	return func(m *model.MachineMark) {
		if isHex40(patchID) {
			m.PatchID = strings.ToLower(patchID)
		}
	}
}

// WithBase sets the pull request base ref when non-empty after trimming.
func WithBase(base string) MarkOption {
	return func(m *model.MachineMark) {
		if b := strings.TrimSpace(base); b != "" {
			m.Base = b
		}
	}
}

// MachineMark constructs a structured machine mark from a verdict and commit SHA.
func MachineMark(sha string, verdict model.Verdict, ts int64, opts ...MarkOption) model.MachineMark {
	v := string(verdict.Kind)
	switch verdict.Kind {
	case model.VerdictClean, model.VerdictSkippedLowRisk, model.VerdictSkippedGenerated:
		v = "clean"
	}
	findings := verdict.Findings
	if findings < 0 {
		findings = 0
	}
	mark := model.MachineMark{
		Version:     1,
		Tool:        "auto-review",
		SHA:         sha,
		Verdict:     v,
		Findings:    findings,
		NonBlocking: verdict.Kind == model.VerdictFindings && verdict.NonBlocking,
		TS:          ts,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&mark)
		}
	}
	return mark
}

// FormatMachineMark encodes a MachineMark as a single-line HTML comment.
func FormatMachineMark(mark model.MachineMark) (string, error) {
	raw, err := json.Marshal(mark)
	if err != nil {
		return "", fmt.Errorf("marshal machine mark: %w", err)
	}
	return fmt.Sprintf("<!-- auto-review: %s -->", raw), nil
}

// ParseMachineMark extracts and decodes the first auto-review HTML comment mark in text.
func ParseMachineMark(text string) (model.MachineMark, error) {
	var mark model.MachineMark
	m := machineMarkRe.FindStringSubmatch(text)
	if len(m) < 2 {
		return mark, errors.New("auto-review machine mark not found")
	}
	raw := strings.TrimSpace(m[1])
	if !strings.HasPrefix(raw, "{") || !strings.HasSuffix(raw, "}") {
		return mark, errors.New("auto-review machine mark is not a JSON object")
	}
	if err := json.Unmarshal([]byte(raw), &mark); err != nil {
		return model.MachineMark{}, fmt.Errorf("invalid auto-review machine mark JSON: %w", err)
	}
	return mark, nil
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

// FormatReviewWithMark appends the v2 review footer and machine mark comment to body.
func FormatReviewWithMark(body, sha string, verdict model.Verdict, ts int64, opts ...MarkOption) (string, error) {
	markStr, err := FormatMachineMark(MachineMark(sha, verdict, ts, opts...))
	if err != nil {
		return "", err
	}
	footer := FormatReviewFooter(sha)
	if body == "" {
		return strings.TrimPrefix(footer, "\n\n") + markStr + "\n", nil
	}
	return strings.TrimRight(body, "\n") + footer + markStr + "\n", nil
}

// IsAutomatedReview reports whether text contains a valid machine mark or automated review footer.
func IsAutomatedReview(text string) bool {
	if text == "" {
		return false
	}
	if _, err := ParseMachineMark(text); err == nil {
		return true
	}
	return strings.Contains(text, "Automated review. Not an approval.") ||
		strings.Contains(text, "_Automated review._")
}
