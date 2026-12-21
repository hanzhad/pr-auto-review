package review

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hanzhad/pr-auto-review/internal/diff"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

var (
	numberedItemRe  = regexp.MustCompile(`^ {0,2}(\d+)\.\s+(.*)$`)
	findingAnchorRe = regexp.MustCompile(`^(?:\*\*)?` + "`" + `([^:` + "`" + `\s]+):(\d+)(?:(?:-|–|\.\.)(\d+))?` + "`" + `(?:\*\*)?(?:$|\s|[:.,;—-])`)
)

// SplitInlineFindings separates diff-anchored findings into GitHub inline diff
// comments while preserving the verdict header, unanchored/out-of-diff findings,
// and trailing <details> blocks in the returned summary body.
func SplitInlineFindings(reviewBody string, dm diff.DiffMap) (string, []model.InlineComment) {
	if reviewBody == "" || len(dm) == 0 {
		return reviewBody, nil
	}

	rawLines := strings.Split(reviewBody, "\n")
	var prefixLines []string
	var suffixLines []string
	type parsedItem struct {
		firstText string
		restLines []string
	}
	var items []parsedItem

	var inFence bool
	var fenceChar byte
	var fenceLen int
	inItems := false
	inSuffix := false

	for _, rawLine := range rawLines {
		line := strings.TrimSuffix(rawLine, "\r")
		if inSuffix {
			suffixLines = append(suffixLines, line)
			continue
		}

		if nextInFence, nextChar, nextLen, isFence := updateCodeFence(line, inFence, fenceChar, fenceLen); isFence {
			inFence, fenceChar, fenceLen = nextInFence, nextChar, nextLen
			if inItems {
				items[len(items)-1].restLines = append(items[len(items)-1].restLines, line)
			} else {
				prefixLines = append(prefixLines, line)
			}
			continue
		}

		if !inFence {
			if strings.HasPrefix(strings.TrimSpace(line), "<details") {
				inSuffix = true
				suffixLines = append(suffixLines, line)
				continue
			}
			if m := numberedItemRe.FindStringSubmatch(line); m != nil {
				inItems = true
				items = append(items, parsedItem{firstText: m[2]})
				continue
			}
		}

		if inItems {
			items[len(items)-1].restLines = append(items[len(items)-1].restLines, line)
		} else {
			prefixLines = append(prefixLines, line)
		}
	}

	if len(items) == 0 {
		return reviewBody, nil
	}

	var comments []model.InlineComment
	var kept []parsedItem
	for _, it := range items {
		it.restLines = trimTrailingBlankLines(it.restLines)
		body := it.firstText
		if len(it.restLines) > 0 {
			body = body + "\n" + strings.Join(it.restLines, "\n")
		}
		if c, ok := matchInlineComment(it.firstText, body, dm); ok {
			comments = append(comments, c)
		} else {
			kept = append(kept, it)
		}
	}

	if len(comments) == 0 {
		return reviewBody, nil
	}

	var sections []string
	if prefix := strings.TrimRight(strings.Join(prefixLines, "\n"), "\n"); prefix != "" {
		sections = append(sections, prefix)
	}
	if len(comments) == 1 {
		sections = append(sections, "_1 finding posted as an inline diff comment._")
	} else {
		sections = append(sections, fmt.Sprintf("_%d findings posted as inline diff comments._", len(comments)))
	}
	if len(kept) > 0 {
		var keptBlocks []string
		for i, it := range kept {
			block := fmt.Sprintf("%d. %s", i+1, it.firstText)
			if len(it.restLines) > 0 {
				block += "\n" + strings.Join(it.restLines, "\n")
			}
			keptBlocks = append(keptBlocks, block)
		}
		sections = append(sections, strings.Join(keptBlocks, "\n\n"))
	}
	if suffix := strings.TrimLeft(strings.Join(suffixLines, "\n"), "\n"); suffix != "" {
		sections = append(sections, suffix)
	}

	summary := strings.Join(sections, "\n\n")
	if strings.HasSuffix(reviewBody, "\n") && !strings.HasSuffix(summary, "\n") {
		summary += "\n"
	}
	return summary, comments
}

func matchInlineComment(firstLine, body string, dm diff.DiffMap) (model.InlineComment, bool) {
	m := findingAnchorRe.FindStringSubmatch(strings.TrimSpace(firstLine))
	if m == nil {
		return model.InlineComment{}, false
	}
	rawPath := m[1]
	startLine, err := strconv.Atoi(m[2])
	if err != nil || startLine <= 0 {
		return model.InlineComment{}, false
	}
	endLine := 0
	if m[3] != "" {
		if n, err := strconv.Atoi(m[3]); err == nil && n > 0 {
			endLine = n
		}
	}
	canonPath, ok := dm.ResolvePath(rawPath)
	if !ok {
		return model.InlineComment{}, false
	}

	if endLine > startLine {
		if dm.SameHunk(canonPath, startLine, endLine) {
			return model.InlineComment{
				Path:      canonPath,
				StartLine: startLine,
				StartSide: "RIGHT",
				Line:      endLine,
				Side:      "RIGHT",
				Body:      body,
			}, true
		}
		if dm.HasRightLine(canonPath, endLine) {
			return model.InlineComment{
				Path: canonPath,
				Line: endLine,
				Side: "RIGHT",
				Body: body,
			}, true
		}
		if dm.HasRightLine(canonPath, startLine) {
			return model.InlineComment{
				Path: canonPath,
				Line: startLine,
				Side: "RIGHT",
				Body: body,
			}, true
		}
		return model.InlineComment{}, false
	}

	if dm.HasRightLine(canonPath, startLine) {
		return model.InlineComment{
			Path: canonPath,
			Line: startLine,
			Side: "RIGHT",
			Body: body,
		}, true
	}
	return model.InlineComment{}, false
}

func updateCodeFence(line string, inFence bool, fenceChar byte, fenceLen int) (bool, byte, int, bool) {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 {
		return inFence, fenceChar, fenceLen, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return inFence, fenceChar, fenceLen, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return inFence, fenceChar, fenceLen, false
	}
	rest := strings.TrimSpace(trimmed[n:])
	if !inFence {
		if ch == '`' && strings.ContainsRune(rest, '`') {
			return inFence, fenceChar, fenceLen, false
		}
		return true, ch, n, true
	}
	if ch == fenceChar && n >= fenceLen && rest == "" {
		return false, 0, 0, true
	}
	return inFence, fenceChar, fenceLen, false
}

func trimTrailingBlankLines(lines []string) []string {
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
