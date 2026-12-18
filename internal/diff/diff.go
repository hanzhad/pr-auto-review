package diff

import (
	"cmp"
	"fmt"
	"path"
	"strings"
	"time"
)

// GeneratedFile records a generated file removed from a patch by StripGenerated.
type GeneratedFile struct {
	Path  string
	Lines int
}

// FileKind classifies a changed file for review guidance and token estimation.
type FileKind string

const (
	KindSource     FileKind = "source"
	KindTests      FileKind = "tests"
	KindGenerated  FileKind = "generated"
	KindDocs       FileKind = "docs"
	KindConfig     FileKind = "config"
	KindMigrations FileKind = "migrations"
	KindVendored   FileKind = "vendored"
	KindBinary     FileKind = "binary"
	KindRenamed    FileKind = "renamed"
)

// FileEntry summarizes one file in a pull request patch.
type FileEntry struct {
	Path  string
	Kind  FileKind
	Lines int
}

var generatedBasenames = map[string]bool{
	"package-lock.json":   true,
	"npm-shrinkwrap.json": true,
	"yarn.lock":           true,
	"pnpm-lock.yaml":      true,
	"bun.lockb":           true,
	"Cargo.lock":          true,
	"poetry.lock":         true,
	"uv.lock":             true,
	"Gemfile.lock":        true,
	"go.sum":              true,
	"composer.lock":       true,
}

type patchSection struct {
	path     string
	lines    int
	isBinary bool
	isRename bool
	hasHunk  bool
	raw      strings.Builder
}

// StripGenerated removes lockfiles, snapshots, and attribute-marked generated files
// from a unified git patch and returns the stripped patch plus dropped file summaries.
func StripGenerated(patch string, markedByAttributes []string) (string, []GeneratedFile) {
	marked := makeStringSet(markedByAttributes)
	sections := parsePatchSections(patch, true)

	var kept strings.Builder
	var dropped []GeneratedFile
	for i := range sections {
		sec := &sections[i]
		if isGeneratedPath(sec.path) || marked[sec.path] {
			dropped = append(dropped, GeneratedFile{
				Path:  sec.path,
				Lines: sec.lines,
			})
			continue
		}
		kept.WriteString(sec.raw.String())
	}
	return kept.String(), dropped
}

// ClassifyPaths classifies every file in patch, applies vendored attributes,
// and appends any previously dropped generated files.
func ClassifyPaths(patch string, vendoredByAttributes []string, dropped []GeneratedFile) []FileEntry {
	vendored := makeStringSet(vendoredByAttributes)
	sections := parsePatchSections(patch, false)

	entries := make([]FileEntry, 0, len(sections)+len(dropped))
	for i := range sections {
		sec := &sections[i]
		kind := pathKind(sec.path)
		if kind != KindGenerated {
			switch {
			case sec.isBinary:
				kind = KindBinary
			case sec.isRename && !sec.hasHunk:
				kind = KindRenamed
			case kind != KindVendored && vendored[sec.path]:
				kind = KindVendored
			}
		}
		entries = append(entries, FileEntry{
			Path:  sec.path,
			Kind:  kind,
			Lines: sec.lines,
		})
	}
	for _, g := range dropped {
		entries = append(entries, FileEntry{
			Path:  g.Path,
			Kind:  KindGenerated,
			Lines: g.Lines,
		})
	}
	return entries
}

// CloseReadEstimate estimates close-read token budget as 19 tokens per line
// for source, config, and migrations files.
func CloseReadEstimate(entries []FileEntry) int {
	totalLines := 0
	for _, e := range entries {
		switch e.Kind {
		case KindSource, KindConfig, KindMigrations:
			totalLines += e.Lines
		}
	}
	return totalLines * 19
}

// PlanNeeded reports whether a reading plan is required and whether close reads exceed readBudget.
func PlanNeeded(lines, files, tokens, planOver, planOverFiles, readBudget int) (needPlan, overBudget bool) {
	overBudget = tokens > readBudget
	needPlan = lines > planOver || files > planOverFiles || overBudget
	return needPlan, overBudget
}

func parsePatchSections(patch string, keepRaw bool) []patchSection {
	if patch == "" {
		return nil
	}
	rawLines := strings.SplitAfter(patch, "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}

	var sections []patchSection
	var current *patchSection
	for _, rawLine := range rawLines {
		line := strings.TrimSuffix(strings.TrimSuffix(rawLine, "\n"), "\r")
		if strings.HasPrefix(line, "diff --git ") {
			sections = append(sections, patchSection{
				path: parseDiffGitPath(line),
			})
			current = &sections[len(sections)-1]
		}
		if current == nil {
			continue
		}
		current.lines++
		if keepRaw {
			current.raw.WriteString(rawLine)
		} else {
			if (strings.HasPrefix(line, "Binary files ") && strings.HasSuffix(line, " differ")) ||
				line == "GIT binary patch" {
				current.isBinary = true
			} else if strings.HasPrefix(line, "rename from ") {
				current.isRename = true
			} else if strings.HasPrefix(line, "@@ ") {
				current.hasHunk = true
			}
		}
	}
	return sections
}

func parseDiffGitPath(line string) string {
	if idx := strings.LastIndex(line, ` "b/`); idx >= 0 && strings.HasSuffix(line, `"`) {
		return line[idx+len(` "b/`) : len(line)-1]
	}
	rest := strings.TrimPrefix(line, "diff --git ")
	if strings.HasPrefix(rest, "a/") && len(rest)%2 == 1 {
		half := (len(rest) - 1) / 2
		if rest[half] == ' ' && strings.HasPrefix(rest[:half], "a/") &&
			strings.HasPrefix(rest[half+1:], "b/") && rest[2:half] == rest[half+3:] {
			return rest[half+3:]
		}
	}
	if idx := strings.LastIndex(line, " b/"); idx >= 0 {
		return strings.TrimSuffix(line[idx+3:], `"`)
	}
	return ""
}

func isGeneratedPath(p string) bool {
	if hasDirSegment(p, "__snapshots__") {
		return true
	}
	base := path.Base(p)
	return generatedBasenames[base] || strings.HasSuffix(base, ".snap")
}

func pathKind(p string) FileKind {
	if isGeneratedPath(p) {
		return KindGenerated
	}
	base := path.Base(p)
	if hasDirSegment(p, "vendor") || hasDirSegment(p, "third_party") || strings.Contains(base, ".min.") {
		return KindVendored
	}
	if hasDirSegment(p, "migrations") ||
		strings.HasSuffix(base, ".sql") ||
		strings.HasPrefix(base, "schema.") ||
		strings.HasSuffix(base, ".prisma") ||
		strings.HasSuffix(base, ".proto") {
		return KindMigrations
	}
	if hasDirSegment(p, ".github") || hasDirSegment(p, "hooks") ||
		strings.HasPrefix(base, "Dockerfile") ||
		(strings.Contains(base, "compose") && (strings.HasSuffix(base, ".yml") || strings.HasSuffix(base, ".yaml"))) ||
		strings.HasSuffix(base, ".toml") ||
		strings.HasSuffix(base, ".ini") ||
		(strings.HasPrefix(base, "settings") && strings.HasSuffix(base, ".json")) ||
		base == "package.json" ||
		base == "Makefile" {
		return KindConfig
	}
	if isTestPath(p, base) {
		return KindTests
	}
	if hasDirSegment(p, "docs") ||
		strings.HasSuffix(base, ".md") ||
		strings.HasSuffix(base, ".mdx") ||
		strings.HasSuffix(base, ".rst") ||
		strings.HasSuffix(base, ".txt") {
		return KindDocs
	}
	return KindSource
}

func isTestPath(p, base string) bool {
	return strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") ||
		hasDirSegment(p, "__tests__") ||
		hasDirSegment(p, "tests") ||
		hasDirSegment(p, "test") ||
		strings.Contains(base, "_test.") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py"))
}

func hasDirSegment(p, seg string) bool {
	return strings.HasPrefix(p, seg+"/") || strings.Contains(p, "/"+seg+"/")
}

func makeStringSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	set := make(map[string]bool, len(items))
	for _, item := range items {
		set[item] = true
	}
	return set
}

func ExtractReadingPlan(raw, sentinel string) string {
	sentinel = cmp.Or(sentinel, "AUTO-REVIEW-BEGIN")
	var buf strings.Builder
	var inPlan, done, seen bool
	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == sentinel {
			seen = true
			break
		}
		if !done && line == "READING-PLAN-BEGIN" && !inPlan {
			inPlan = true
		} else if inPlan && line == "READING-PLAN-END" {
			inPlan, done = false, true
		} else if inPlan && !strings.Contains(line, "<details") && !strings.Contains(line, "</details") {
			buf.WriteString(line + "\n")
		}
	}
	if !seen || !done || strings.TrimSpace(buf.String()) == "" {
		return ""
	}
	return "<details><summary>Reading plan</summary>\n\n" + buf.String() + "</details>\n"
}

func ScopeCheck(review string, entries []FileEntry) (string, []string) {
	if len(entries) == 0 {
		return review, nil
	}
	s, e, block := strings.Index(review, "<details><summary>Read:"), -1, ""
	if s >= 0 {
		if rel := strings.Index(review[s:], "</details>"); rel >= 0 {
			e = s + rel + len("</details>")
			block = review[s:e]
		}
	}
	baseCount := make(map[string]int, len(entries))
	for _, x := range entries {
		baseCount[path.Base(x.Path)]++
	}
	var missing, quoted []string
	for _, x := range entries {
		if b := path.Base(x.Path); block == "" || (!strings.Contains(block, "`"+x.Path+"`") && !(baseCount[b] == 1 && strings.Contains(block, "`"+b+"`"))) {
			missing, quoted = append(missing, x.Path), append(quoted, "`"+x.Path+"`")
		}
	}
	if len(missing) == 0 {
		return review, nil
	}
	list := strings.Join(quoted, ", ")
	if e >= 0 {
		u := strings.Replace(block, "</summary>", fmt.Sprintf(" · %d not accounted for</summary>", len(missing)), 1)
		return review[:s] + strings.Replace(u, "</details>", "| not accounted for | "+list+" |\n</details>", 1) + review[e:], missing
	}
	return strings.TrimRight(review, "\n") + "\n\n<details><summary>Read: scope block missing · not accounted for</summary>\n\n| how | files |\n|---|---|\n| not accounted for | " + list + " |\n</details>\n", missing
}

func ReviewerTimeout(lines int, needPlan bool, base time.Duration, planOver int) time.Duration {
	if base <= 0 {
		base = 900 * time.Second
	}
	if planOver <= 0 {
		planOver = 1500
	}
	if lines > planOver {
		needPlan = true
	}
	if !needPlan {
		return base
	}
	return min(max(base*2, base+(base*time.Duration(max(0, lines)-planOver))/time.Duration(planOver*2)), base*4)
}
