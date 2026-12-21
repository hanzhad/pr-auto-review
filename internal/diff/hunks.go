package diff

import (
	"strconv"
	"strings"
)

// DiffMap maps normalized diff file paths to valid right-side line numbers and their 1-based hunk index.
type DiffMap map[string]map[int]int

// ParseHunkLines parses a unified git patch and records valid right-side line numbers
// (added '+' and context ' ' lines) mapped to their 1-based hunk index per file.
func ParseHunkLines(patch string) DiffMap {
	if patch == "" {
		return DiffMap{}
	}
	dm := make(DiffMap)
	var curPath string
	var deleted, binary, inHunk bool
	var hunkIdx, rightLine int

	for _, rawLine := range strings.Split(patch, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if strings.HasPrefix(line, "diff --git ") {
			curPath = normalizeLookupPath(parseDiffGitPath(line))
			deleted, binary, inHunk = false, false, false
			hunkIdx, rightLine = 0, 0
			continue
		}
		if curPath == "" {
			continue
		}
		if line == "+++ /dev/null" || strings.HasPrefix(line, "deleted file mode ") {
			deleted, inHunk = true, false
			delete(dm, curPath)
			continue
		}
		if (strings.HasPrefix(line, "Binary files ") && strings.HasSuffix(line, " differ")) ||
			line == "GIT binary patch" {
			binary, inHunk = true, false
			delete(dm, curPath)
			continue
		}
		if deleted || binary {
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			start, count, ok := parseRightHunkRange(line)
			if !ok || count <= 0 || start <= 0 {
				inHunk = false
				continue
			}
			hunkIdx++
			rightLine = start
			inHunk = true
			continue
		}
		if !inHunk {
			continue
		}
		switch {
		case strings.HasPrefix(line, "\\ "):
			// "\ No newline at end of file" does not advance line numbers.
		case strings.HasPrefix(line, "+"), strings.HasPrefix(line, " "):
			if dm[curPath] == nil {
				dm[curPath] = make(map[int]int)
			}
			dm[curPath][rightLine] = hunkIdx
			rightLine++
		case strings.HasPrefix(line, "-"):
			// Deleted left-side line does not advance right-side line numbers.
		default:
			inHunk = false
		}
	}
	return dm
}

// HasRightLine reports whether line is a valid right-side line inside a diff hunk for filePath.
func (m DiffMap) HasRightLine(filePath string, line int) bool {
	if line <= 0 {
		return false
	}
	_, ok := m.fileLines(filePath)[line]
	return ok
}

// SameHunk reports whether startLine and endLine are valid right-side lines in the same hunk for filePath.
func (m DiffMap) SameHunk(filePath string, startLine, endLine int) bool {
	if startLine <= 0 || endLine <= 0 || startLine > endLine {
		return false
	}
	lines := m.fileLines(filePath)
	h1, ok1 := lines[startLine]
	h2, ok2 := lines[endLine]
	return ok1 && ok2 && h1 == h2
}

// ResolvePath returns the canonical diff path for filePath if present in m.
func (m DiffMap) ResolvePath(filePath string) (string, bool) {
	if len(m) == 0 {
		return "", false
	}
	p := normalizeLookupPath(filePath)
	if _, ok := m[p]; ok {
		return p, true
	}
	if strings.HasPrefix(p, "b/") {
		trimmed := strings.TrimPrefix(p, "b/")
		if _, ok := m[trimmed]; ok {
			return trimmed, true
		}
	}
	return "", false
}

func (m DiffMap) fileLines(filePath string) map[int]int {
	if p, ok := m.ResolvePath(filePath); ok {
		return m[p]
	}
	return nil
}

func normalizeLookupPath(p string) string {
	p = strings.TrimSpace(p)
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	return p
}

func parseRightHunkRange(line string) (start, count int, ok bool) {
	rest := strings.TrimPrefix(line, "@@ ")
	endIdx := strings.Index(rest, " @@")
	if endIdx < 0 {
		return 0, 0, false
	}
	header := rest[:endIdx]
	plusIdx := strings.Index(header, "+")
	if plusIdx < 0 {
		return 0, 0, false
	}
	rightSpec := header[plusIdx+1:]
	if sp := strings.IndexByte(rightSpec, ' '); sp >= 0 {
		rightSpec = rightSpec[:sp]
	}
	if comma := strings.IndexByte(rightSpec, ','); comma >= 0 {
		s, err1 := strconv.Atoi(rightSpec[:comma])
		c, err2 := strconv.Atoi(rightSpec[comma+1:])
		if err1 != nil || err2 != nil {
			return 0, 0, false
		}
		return s, c, true
	}
	s, err := strconv.Atoi(rightSpec)
	if err != nil {
		return 0, 0, false
	}
	return s, 1, true
}
