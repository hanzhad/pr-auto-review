package scan

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	maxPublicIssue = 99
	ownRepo        = "hanzhad/pr-auto-review"
	categoryRef    = "issue reference"
)

var (
	syntheticTestOwners = map[string]struct{}{
		"acme": {}, "other": {}, "external": {}, "org": {}, "o": {}, "example": {}, "old": {},
	}
	genericHomeNames = map[string]struct{}{
		"node": {}, "user": {}, "runner": {},
	}
	allowedEmails = map[string]struct{}{
		"noreply@github.com":    {},
		"noreply@anthropic.com": {},
		"git@github.com":        {},
	}
	allowedEmailDomains = map[string]struct{}{
		"users.noreply.github.com": {},
		"example.com":              {},
		"example.org":              {},
		"example.net":              {},
	}

	namePat  = `[A-Za-z0-9_.-]+`
	emailPat = `[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+`

	// Each pattern is written so its own source text does not match it.
	tokenRes = []*regexp.Regexp{
		regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`),
		regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`),
		regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{20,}`),
		regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		regexp.MustCompile(`xox[abprs]-[A-Za-z0-9-]{10,}`),
		regexp.MustCompile("-----BEGIN " + "(?:[A-Z0-9]+ )*PRIVATE KEY-----"),
	}
	unixHomeRe        = regexp.MustCompile(`/(?:` + "ho" + "me|" + "Us" + `ers)/(` + namePat + `)/`)
	winHomeRe         = regexp.MustCompile(`[A-Za-z]:[\\/]+` + "Us" + `ers[\\/]+(` + namePat + `)`)
	emailRe           = regexp.MustCompile(emailPat)
	repoRefRe         = regexp.MustCompile(`(` + namePat + `)/(` + namePat + `)#\d+\b`)
	urlRefRe          = regexp.MustCompile(`github\.com/(` + namePat + `)/(` + namePat + `)/(?:issues|pull)/\d+`)
	bareRefRe         = regexp.MustCompile(`#(\d+)`)
	adrRe             = regexp.MustCompile(`\b` + `ADR-` + `\d+`)
	docsRe            = regexp.MustCompile(`\b` + `docs/00` + `\d+`)
	separatorsRe      = regexp.MustCompile(`[-_.\s]+`)
	trailerRe         = regexp.MustCompile(`^[A-Za-z][A-Za-z-]*:\s`)
	coauthorTrailerRe = regexp.MustCompile(`(?i)^Co-authored-by:\s+[^<>]*<(` + emailPat + `)>\s*$`)
	hunkHeaderRe      = regexp.MustCompile(`^@@ -\S+ \+(\d+)`)
)

// DenyTerm represents one normalized private deny-list entry and its 1-based line number.
type DenyTerm struct {
	Line int
	Term string
}

// Squash lower-cases text and strips word separators (-, _, ., whitespace).
func Squash(text string) string {
	return separatorsRe.ReplaceAllString(strings.ToLower(text), "")
}

// LoadDeny reads a newline-delimited deny-list file and returns normalized terms.
func LoadDeny(path string) ([]DenyTerm, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var terms []DenyTerm
	for idx, line := range splitLines(string(raw)) {
		if term := Squash(line); term != "" {
			terms = append(terms, DenyTerm{Line: idx + 1, Term: term})
		}
	}
	return terms, nil
}

func emailAllowed(addr string) bool {
	lower := strings.ToLower(addr)
	if _, ok := allowedEmails[lower]; ok {
		return true
	}
	at := strings.IndexByte(lower, '@')
	if at < 0 {
		return false
	}
	_, ok := allowedEmailDomains[lower[at+1:]]
	return ok
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isRepoRefPrevBlocked(b byte) bool {
	return isWordByte(b) || b == '.' || b == '-'
}

func isBareRefPrevBlocked(b byte) bool {
	return isWordByte(b) || b == '/' || b == '&' || b == '#' || b == '.' || b == '-'
}

func isBareRefNextBlocked(b byte) bool {
	return isWordByte(b) || b == '-'
}

// Categories returns the finding categories present in one line without matched values.
func Categories(line string, deny []DenyTerm) []string {
	var found []string
	for _, rx := range tokenRes {
		if rx.MatchString(line) {
			found = append(found, "token")
			break
		}
	}

	hasHome := false
	for _, m := range unixHomeRe.FindAllStringSubmatch(line, -1) {
		if _, ok := genericHomeNames[m[1]]; !ok {
			hasHome = true
			break
		}
	}
	if !hasHome {
		for _, m := range winHomeRe.FindAllStringSubmatch(line, -1) {
			if _, ok := genericHomeNames[m[1]]; !ok {
				hasHome = true
				break
			}
		}
	}
	if hasHome {
		found = append(found, "home path")
	}

	for _, addr := range emailRe.FindAllString(line, -1) {
		if !emailAllowed(addr) {
			found = append(found, "email")
			break
		}
	}

	badRef := false
	for _, m := range repoRefRe.FindAllStringSubmatchIndex(line, -1) {
		if m[0] > 0 && isRepoRefPrevBlocked(line[m[0]-1]) {
			continue
		}
		owner := strings.ToLower(line[m[2]:m[3]])
		repo := strings.ToLower(line[m[4]:m[5]])
		if owner+"/"+repo != ownRepo {
			if _, ok := syntheticTestOwners[owner]; !ok {
				badRef = true
				break
			}
		}
	}
	if !badRef {
		for _, m := range urlRefRe.FindAllStringSubmatch(line, -1) {
			owner := strings.ToLower(m[1])
			repo := strings.ToLower(m[2])
			if owner+"/"+repo != ownRepo {
				if _, ok := syntheticTestOwners[owner]; !ok {
					badRef = true
					break
				}
			}
		}
	}
	if !badRef {
		for _, m := range bareRefRe.FindAllStringSubmatchIndex(line, -1) {
			if m[0] > 0 && isBareRefPrevBlocked(line[m[0]-1]) {
				continue
			}
			if m[1] < len(line) && isBareRefNextBlocked(line[m[1]]) {
				continue
			}
			digits := line[m[2]:m[3]]
			if len(digits) == 6 || len(digits) == 8 {
				continue
			}
			n, err := strconv.Atoi(digits)
			if err != nil || n > maxPublicIssue {
				badRef = true
				break
			}
		}
	}
	if badRef || adrRe.MatchString(line) || docsRe.MatchString(line) {
		found = append(found, categoryRef)
	}

	if len(deny) > 0 {
		squashed := Squash(line)
		for _, d := range deny {
			if strings.Contains(squashed, d.Term) {
				found = append(found, fmt.Sprintf("deny-list entry %d", d.Line))
			}
		}
	}
	return found
}

// DropAllowedEmails strips allow-listed email addresses from commit metadata lines.
// For a Co-authored-by trailer carrying only allow-listed addresses, it clears the line.
func DropAllowedEmails(line string) string {
	if m := coauthorTrailerRe.FindStringSubmatch(line); m != nil && emailAllowed(m[1]) {
		allAllowed := true
		for _, addr := range emailRe.FindAllString(line, -1) {
			if !emailAllowed(addr) {
				allAllowed = false
				break
			}
		}
		if allAllowed {
			return ""
		}
	}
	return emailRe.ReplaceAllStringFunc(line, func(addr string) string {
		if emailAllowed(addr) {
			return ""
		}
		return addr
	})
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSuffix(text, "\n")
	return strings.Split(text, "\n")
}

// ScanText scans lines of text and formats findings as "<where>:<line>: <category>".
func ScanText(where, text string, deny []DenyTerm, start int, exempt func(string) bool) []string {
	var findings []string
	for offset, line := range splitLines(text) {
		if exempt != nil && exempt(line) {
			line = DropAllowedEmails(line)
		}
		for _, cat := range Categories(line, deny) {
			findings = append(findings, fmt.Sprintf("%s:%d: %s", where, start+offset, cat))
		}
	}
	return findings
}

// ScanName checks a file path for home paths, emails, and deny-list terms.
func ScanName(where, path string, deny []DenyTerm) []string {
	var findings []string
	for _, cat := range Categories("/"+path, deny) {
		if cat == "home path" || cat == "email" || strings.HasPrefix(cat, "deny-list") {
			findings = append(findings, fmt.Sprintf("%s:0: %s", where, cat))
		}
	}
	return findings
}

type fileEntry struct {
	full  string
	label string
}

// ScanTree scans a file or directory tree for disallowed content and binary files.
func ScanTree(root string, deny []DenyTerm) ([]string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	var files []fileEntry
	named := info.IsDir()
	if !named {
		files = []fileEntry{{full: root, label: root}}
	} else {
		err = walkSorted(root, root, &files)
		if err != nil {
			return nil, err
		}
	}

	var findings []string
	for idx, f := range files {
		if named {
			findings = append(findings, ScanName(fmt.Sprintf("[file name %d]", idx+1), f.label, deny)...)
		}
		linfo, err := os.Lstat(f.full)
		if err != nil {
			return nil, err
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		data, err := os.ReadFile(f.full)
		if err != nil {
			return nil, err
		}
		probe := data
		if len(probe) > 8000 {
			probe = probe[:8000]
		}
		if bytes.IndexByte(probe, 0) >= 0 {
			findings = append(findings, fmt.Sprintf("%s:0: binary file", f.label))
			continue
		}
		findings = append(findings, ScanText(f.label, string(data), deny, 1, nil)...)
	}
	return findings, nil
}

func walkSorted(root, dir string, files *[]fileEntry) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var dirs, nonDirs []fs.DirEntry
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			if name == ".git" || name == "__pycache__" {
				continue
			}
			dirs = append(dirs, e)
		} else {
			nonDirs = append(nonDirs, e)
		}
	}
	sort.Slice(nonDirs, func(i, j int) bool { return nonDirs[i].Name() < nonDirs[j].Name() })
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name() < dirs[j].Name() })
	for _, f := range nonDirs {
		full := filepath.Join(dir, f.Name())
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		*files = append(*files, fileEntry{full: full, label: filepath.ToSlash(rel)})
	}
	for _, d := range dirs {
		if err := walkSorted(root, filepath.Join(dir, d.Name()), files); err != nil {
			return err
		}
	}
	return nil
}

func runGit(repoDir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if repoDir != "" {
		cmd.Dir = repoDir
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s failed", args[0])
	}
	return string(out), nil
}

func parseHistoryRecord(record string) (string, string, string, string, error) {
	parts := strings.SplitN(record, "\x1f", 4)
	if len(parts) < 4 {
		return "", "", "", "", fmt.Errorf("malformed git log record")
	}
	return parts[0], parts[1], parts[2], parts[3], nil
}

// ScanHistory scans git commit metadata, paths, binaries, and added diff lines.
func ScanHistory(repoDir string, revArgs []string, deny []DenyTerm) ([]string, error) {
	logArgs := append([]string{"log", "-z", "--format=%H%x1f%ae%x1f%ce%x1f%B"}, revArgs...)
	logOut, err := runGit(repoDir, logArgs...)
	if err != nil {
		return nil, err
	}
	always := func(string) bool { return true }
	var findings []string
	for _, record := range strings.Split(logOut, "\x00") {
		if record == "" {
			continue
		}
		sha, author, committer, message, err := parseHistoryRecord(record)
		if err != nil {
			return nil, err
		}
		short := sha
		if len(short) > 12 {
			short = short[:12]
		}
		findings = append(findings, ScanText(short+"[author]", author, deny, 1, always)...)
		findings = append(findings, ScanText(short+"[committer]", committer, deny, 1, always)...)
		findings = append(findings, ScanText(short+"[message]", message, deny, 1, trailerRe.MatchString)...)

		pathsOut, err := runGit(repoDir, "show", "--format=", "--root", "-m", "--name-only", "--diff-filter=AR", "-z", "--no-color", sha)
		if err != nil {
			return nil, err
		}
		for _, name := range strings.Split(pathsOut, "\x00") {
			if name != "" {
				findings = append(findings, ScanName(short+"[path]", name, deny)...)
			}
		}

		numstatOut, err := runGit(repoDir, "-c", "core.quotepath=off", "show", "--format=", "--root", "-m", "--numstat", "--diff-filter=AR", "--no-color", sha)
		if err != nil {
			return nil, err
		}
		for _, line := range splitLines(numstatOut) {
			if strings.HasPrefix(line, "-\t-\t") {
				findings = append(findings, fmt.Sprintf("%s[path]:0: binary file", short))
			}
		}

		diffOut, err := runGit(repoDir, "show", "--format=", "--root", "-m", "-U0", "--no-color", "--no-ext-diff", sha)
		if err != nil {
			return nil, err
		}
		inHunk := false
		lineNum := 0
		for _, line := range splitLines(diffOut) {
			switch {
			case strings.HasPrefix(line, "diff --git"):
				inHunk = false
			case strings.HasPrefix(line, "@@"):
				lineNum = 0
				if m := hunkHeaderRe.FindStringSubmatch(line); m != nil {
					if n, convErr := strconv.Atoi(m[1]); convErr == nil {
						lineNum = n
					}
				}
				inHunk = true
			case inHunk && strings.HasPrefix(line, "+"):
				findings = append(findings, ScanText(short+"[diff]", line[1:], deny, lineNum, nil)...)
				lineNum++
			}
		}
	}
	return findings, nil
}
