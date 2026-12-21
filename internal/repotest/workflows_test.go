package repotest_test

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	usesRe      = regexp.MustCompile(`^\s*(?:-\s*)?uses:\s*['"]?([^'"\s#]+)['"]?`)
	pinnedSHARe = regexp.MustCompile(`^[^@]+@[0-9a-f]{40}$`)
)

func extractJobs(workflowText string) map[string]string {
	jobs := map[string][]string{}
	inJobs := false
	currentJob := ""
	jobsStart := regexp.MustCompile(`^jobs:\s*(?:#.*)?$`)
	jobName := regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*(?:#.*)?$`)

	for _, line := range strings.Split(workflowText, "\n") {
		if jobsStart.MatchString(line) {
			inJobs = true
			currentJob = ""
			continue
		}
		if inJobs && line != "" && line[0] != ' ' && line[0] != '\t' && line[0] != '#' {
			break
		}
		if !inJobs {
			continue
		}
		if m := jobName.FindStringSubmatch(line); m != nil {
			currentJob = m[1]
			jobs[currentJob] = []string{line}
		} else if currentJob != "" {
			jobs[currentJob] = append(jobs[currentJob], line)
		}
	}
	out := make(map[string]string, len(jobs))
	for name, lines := range jobs {
		out[name] = strings.Join(lines, "\n")
	}
	return out
}

func extractTopBlock(workflowText, key string) string {
	startRe := regexp.MustCompile(`^` + regexp.QuoteMeta(key) + `:\s*(?:#.*)?$`)
	var lines []string
	inBlock := false
	for _, line := range strings.Split(workflowText, "\n") {
		if startRe.MatchString(line) {
			inBlock = true
			lines = append(lines, line)
			continue
		}
		if inBlock && line != "" && line[0] != ' ' && line[0] != '\t' && line[0] != '#' {
			break
		}
		if inBlock {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func TestAllWorkflowsPinnedTo40CharSHA(t *testing.T) {
	root := repoRoot(t)
	wfDir := filepath.Join(root, ".github", "workflows")
	for _, name := range []string{"ci.yml", "release.yml"} {
		if _, err := os.Stat(filepath.Join(wfDir, name)); err != nil {
			t.Fatalf(".github/workflows/%s missing: %v", name, err)
		}
	}

	ymlFiles, _ := filepath.Glob(filepath.Join(wfDir, "*.yml"))
	yamlFiles, _ := filepath.Glob(filepath.Join(wfDir, "*.yaml"))
	allFiles := append(ymlFiles, yamlFiles...)
	sort.Strings(allFiles)
	if len(allFiles) == 0 {
		t.Fatal("no workflow files found")
	}

	for _, wf := range allFiles {
		text := readCleanUTF8LF(t, wf)
		var refs []string
		for idx, line := range strings.Split(text, "\n") {
			m := usesRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			ref := m[1]
			refs = append(refs, ref)
			if !pinnedSHARe.MatchString(ref) {
				t.Errorf("%s:%d: unpinned action reference %q", filepath.Base(wf), idx+1, ref)
			}
		}
		if len(refs) == 0 {
			t.Errorf("%s must contain at least one uses: reference", filepath.Base(wf))
		}
	}
}

func TestCIWorkflowPureGoJobsAndDockerIsolation(t *testing.T) {
	root := repoRoot(t)
	text := readCleanUTF8LF(t, filepath.Join(root, ".github", "workflows", "ci.yml"))
	jobs := extractJobs(text)

	for _, required := range []string{"go", "scan", "docker-isolation"} {
		if _, ok := jobs[required]; !ok {
			t.Fatalf("ci.yml missing job %q", required)
		}
	}
	if _, hasPython := jobs["python"]; hasPython {
		t.Errorf("ci.yml must not define python job")
	}
	for _, forbidden := range []string{"python3", "scripts/scan.py"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("ci.yml must not reference %q", forbidden)
		}
	}

	goJob := jobs["go"]
	for _, pat := range []string{
		`\bgo\s+vet\s+\./\.\.\.`,
		`\bgo\s+test\s+-race\s+\./\.\.\.`,
		`AUTO_REVIEW_SMOKE_BIN=[^\n]*auto-review-linux-amd64[^\n]*\bgo\s+test\s+-race\s+\./cmd/auto-review\b`,
	} {
		if !regexp.MustCompile(pat).MatchString(goJob) {
			t.Errorf("ci.yml go job missing pattern %q", pat)
		}
	}
	for _, tok := range []string{"CGO_ENABLED=0", "linux", "darwin", "amd64", "arm64", "./cmd/auto-review"} {
		if !strings.Contains(goJob, tok) {
			t.Errorf("ci.yml go job missing token %q", tok)
		}
	}

	scanJob := jobs["scan"]
	for _, tok := range []string{"actions/setup-go", "go run ./cmd/repo-scan --tree .", "go run ./cmd/repo-scan --history"} {
		if !strings.Contains(scanJob, tok) {
			t.Errorf("ci.yml scan job missing %q", tok)
		}
	}

	dockerJob := jobs["docker-isolation"]
	for _, pat := range []string{
		`\bdocker\s+build\b`,
		`\bdocker\s+run\b`,
		`--cap-drop(?:=|\s+)ALL\b`,
		`--cap-add(?:=|\s+)SETUID\b`,
		`--cap-add(?:=|\s+)SETGID\b`,
		`--security-opt(?:=|\s+)no-new-privileges(?::true)?\b`,
		`\bprobe\b`,
		`\bgo\s+test\s+-c\b[^\n]*\./cmd/auto-review`,
		`\bjq\b`,
	} {
		if !regexp.MustCompile(pat).MatchString(dockerJob) {
			t.Errorf("ci.yml docker-isolation missing pattern %q", pat)
		}
	}
	for _, target := range expectedTmpfsTargets {
		pat := `--tmpfs(?:=|\s+)` + regexp.QuoteMeta(target) + `(?:[:\s"']|$)`
		if !regexp.MustCompile(pat).MatchString(dockerJob) {
			t.Errorf("ci.yml docker-isolation missing tmpfs mount for %q", target)
		}
	}
	if regexp.MustCompile(`(?:-v|--volume|--mount)[^\n]*/var/run/docker\.sock`).MatchString(dockerJob) {
		t.Errorf("ci.yml docker-isolation must not mount docker.sock")
	}
	for _, tok := range []string{
		"--read-only", "docker.sock", "git merge-base", "git diff --name-only",
		"github.event_name", `run="true"`, "docs/.*",
		"AUTO_REVIEW_SMOKE_BIN=/usr/local/bin/auto-review",
		"GO_WANT_PRIVDROP_HELPER=1", "TestDropToGateUIDSubprocess",
	} {
		if !strings.Contains(dockerJob, tok) {
			t.Errorf("ci.yml docker-isolation missing %q", tok)
		}
	}
}

func TestReleaseWorkflowPureGoVerifyAndPublish(t *testing.T) {
	root := repoRoot(t)
	text := readCleanUTF8LF(t, filepath.Join(root, ".github", "workflows", "release.yml"))

	for _, forbidden := range []string{"python3", "scripts/scan.py"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("release.yml must not reference %q", forbidden)
		}
	}

	onBlock := extractTopBlock(text, "on")
	if !regexp.MustCompile(`(?m)^\s+tags:\s*(?:\n\s+-\s*['"]?v\*['"]?|\s*\[['"]?v\*['"]?\])`).MatchString(onBlock) {
		t.Errorf("release.yml on: missing v* tag trigger")
	}
	if !regexp.MustCompile(`(?m)^\s+workflow_dispatch:`).MatchString(onBlock) {
		t.Errorf("release.yml on: missing workflow_dispatch")
	}
	if strings.Contains(text, "write-all") {
		t.Errorf("release.yml must not use write-all")
	}

	topPerms := extractTopBlock(text, "permissions")
	if strings.Contains(topPerms, "write") || !regexp.MustCompile(`\bcontents:\s*read\b`).MatchString(topPerms) {
		t.Errorf("release.yml top-level permissions must be read-only contents: read")
	}

	jobs := extractJobs(text)
	var contentWriteJobs, pkgWriteJobs []string
	contentWriteRe := regexp.MustCompile(`(?m)^\s+permissions:\s*(?:\n\s+[a-z-]+:\s*[a-z]+\s*)*?\bcontents:\s*write\b`)
	pkgWriteRe := regexp.MustCompile(`(?m)^\s+permissions:\s*(?:\n\s+[a-z-]+:\s*[a-z]+\s*)*?\bpackages:\s*write\b`)
	for name, block := range jobs {
		if contentWriteRe.MatchString(block) {
			contentWriteJobs = append(contentWriteJobs, name)
		}
		if pkgWriteRe.MatchString(block) {
			pkgWriteJobs = append(pkgWriteJobs, name)
		}
	}
	if len(contentWriteJobs) != 1 {
		t.Errorf("expected 1 contents: write job, got %v", contentWriteJobs)
	}
	if len(pkgWriteJobs) != 1 {
		t.Errorf("expected 1 packages: write job, got %v", pkgWriteJobs)
	} else {
		ghcrJob := jobs[pkgWriteJobs[0]]
		if !strings.Contains(ghcrJob, "ghcr.io") {
			t.Errorf("GHCR publish job must target ghcr.io")
		}
		if !strings.Contains(ghcrJob, "docker/login-action") && !strings.Contains(ghcrJob, "docker login") {
			t.Errorf("GHCR publish job must log in to ghcr.io")
		}
		hasBuildPush := strings.Contains(ghcrJob, "docker/build-push-action") &&
			regexp.MustCompile(`(?m)^\s+push:\s*true\b`).MatchString(ghcrJob)
		hasDockerCLI := regexp.MustCompile(`\bdocker\s+build\b`).MatchString(ghcrJob) &&
			regexp.MustCompile(`\bdocker\s+push\b`).MatchString(ghcrJob)
		if !hasBuildPush && !hasDockerCLI {
			t.Errorf("GHCR publish job must build and push container image")
		}
	}

	for _, tok := range []string{"CGO_ENABLED=0", "linux", "darwin", "amd64", "arm64", "./cmd/auto-review", "SHA256SUMS"} {
		if !strings.Contains(text, tok) {
			t.Errorf("release.yml missing %q", tok)
		}
	}
	if !strings.Contains(strings.ToLower(text), "sha256sum") {
		t.Errorf("release.yml missing sha256sum")
	}
	if !strings.Contains(text, "gh release") && !strings.Contains(text, "action-gh-release") {
		t.Errorf("release.yml must publish via gh release or action-gh-release")
	}

	verifyJob, ok := jobs["verify"]
	if !ok {
		t.Fatalf("release.yml missing verify job")
	}
	if !regexp.MustCompile(`(?m)^\s+permissions:\s*\n\s+contents:\s*read\b`).MatchString(verifyJob) || strings.Contains(verifyJob, "write") {
		t.Errorf("release.yml verify job must have read-only permissions")
	}
	for _, pat := range []string{
		`go\s+run\s+\./cmd/repo-scan\s+--tree\s+\.`,
		`\bgo\s+vet\s+\./\.\.\.`,
		`\bgo\s+test\s+-race\s+\./\.\.\.`,
		`AUTO_REVIEW_SMOKE_BIN=[^\n]*auto-review-linux-amd64[^\n]*\bgo\s+test\s+-race\s+\./cmd/auto-review\b`,
	} {
		if !regexp.MustCompile(pat).MatchString(verifyJob) {
			t.Errorf("release.yml verify job missing pattern %q", pat)
		}
	}
	for _, tok := range []string{"CGO_ENABLED=0", "auto-review-linux-amd64"} {
		if !strings.Contains(verifyJob, tok) {
			t.Errorf("release.yml verify job missing %q", tok)
		}
	}

	needsVerifyRe := regexp.MustCompile(`(?m)^\s+needs:\s*(?:verify|\[\s*verify\s*\])\s*$`)
	for _, publishJob := range []string{"release", "container"} {
		block, ok := jobs[publishJob]
		if !ok {
			t.Errorf("release.yml missing %q job", publishJob)
			continue
		}
		if !needsVerifyRe.MatchString(block) {
			t.Errorf("release.yml %q job must declare needs: verify", publishJob)
		}
	}
}

func TestNoLegacyPythonFilesRemain(t *testing.T) {
	root := repoRoot(t)
	if _, err := os.Stat(filepath.Join(root, "scripts", "scan.py")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("scripts/scan.py must be removed (stat err=%v)", err)
	}
	pyTests, err := filepath.Glob(filepath.Join(root, "tests", "*.py"))
	if err != nil {
		t.Fatalf("glob tests/*.py: %v", err)
	}
	if len(pyTests) != 0 {
		t.Errorf("legacy Python test files must be removed: %v", pyTests)
	}
}
