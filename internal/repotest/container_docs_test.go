package repotest_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/scan"
	"go.yaml.in/yaml/v3"
)

const expectedRequirementsSHA256 = "ed78cf8e84dfb683e69d54593bd9b4bdcf7e3029162617cdda280f4d5d9213c0"

var (
	namedVolumes = []string{
		"auto-review-state",
		"auto-review-clones",
		"auto-review-material",
		"auto-review-runtime",
	}
	expectedTmpfsTargets = []string{
		"/tmp",
		"/ho" + "me/reviewer",
		"/ho" + "me/rv",
	}
	staleV1DocRefs = []string{
		"auto-review.sh",
		"entrypoint.sh",
		"unlock-token",
		"sync-tokens.sh",
		"bin/auto-review",
		"projects.json",
		"projects.example.json",
		"adapters/code",
		"adapters/task",
		"adapters/harness",
		"test-auto-review-",
		"auto_review_mcp.py",
		"auto_review_setup",
		"auto_review_toggle",
		"credential set",
		"credential list",
		"claude-token",
	}
)

func TestDockerfileMultistageUsersPackagesAndEntrypoint(t *testing.T) {
	root := repoRoot(t)
	text := readCleanUTF8LF(t, filepath.Join(root, "Dockerfile"))

	fromRe := regexp.MustCompile(`(?im)^FROM\s+([^\s]+)`)
	matches := fromRe.FindAllStringSubmatch(text, -1)
	if len(matches) < 2 {
		t.Fatalf("expected multi-stage FROM, got %d stages", len(matches))
	}
	if matches[0][1] != "golang:1.24-bookworm" {
		t.Errorf("first FROM = %q, want golang:1.24-bookworm", matches[0][1])
	}
	if matches[len(matches)-1][1] != "ubuntu:24.04" {
		t.Errorf("last FROM = %q, want ubuntu:24.04", matches[len(matches)-1][1])
	}

	runtimeIdx := strings.Index(strings.ToLower(text), "from ubuntu:24.04")
	if runtimeIdx <= 0 {
		t.Fatalf("missing runtime stage from ubuntu:24.04")
	}
	builderStage := text[:runtimeIdx]
	runtimeStage := text[runtimeIdx:]

	for _, tok := range []string{"CGO_ENABLED=0", "go build"} {
		if !strings.Contains(builderStage, tok) {
			t.Errorf("Dockerfile builder stage missing %q", tok)
		}
	}
	for _, pkg := range []string{"tini", "ca-certificates", "git", "nodejs", "@anthropic-ai/claude-code", "agy"} {
		if !strings.Contains(runtimeStage, pkg) {
			t.Errorf("Dockerfile runtime stage missing %q", pkg)
		}
	}

	for _, pat := range []string{
		`groupadd[^\n]*\b10001\b[^\n]*\breviewer\b`,
		`useradd[^\n]*\b10001\b[^\n]*\breviewer\b`,
		`groupadd[^\n]*\b10002\b[^\n]*\brv\b`,
		`useradd[^\n]*\b10002\b[^\n]*\brv\b`,
		`(?m)^ENTRYPOINT\s+\["/usr/bin/tini",\s*"-s",\s*"--",\s*"/usr/local/bin/auto-review"\]\s*$`,
		`(?m)^CMD\s+\["daemon"\]\s*$`,
	} {
		if !regexp.MustCompile(pat).MatchString(runtimeStage) {
			t.Errorf("Dockerfile runtime stage missing pattern %q", pat)
		}
	}

	if strings.Contains(text, "docker.sock") {
		t.Errorf("Dockerfile must not reference docker.sock")
	}
	for _, obsolete := range []string{"auto-review.sh", "entrypoint.sh", "projects.json", "lib/", "adapters/"} {
		if strings.Contains(text, obsolete) {
			t.Errorf("Dockerfile still references v1 artifact %q", obsolete)
		}
	}
}

func TestDockerComposeHardenedIsolationAndVolumes(t *testing.T) {
	root := repoRoot(t)
	text := readCleanUTF8LF(t, filepath.Join(root, "docker-compose.yml"))

	if strings.Contains(text, "docker.sock") {
		t.Errorf("docker-compose.yml must not reference docker.sock")
	}
	for _, obsolete := range []string{"projects.json", "AUTO_REVIEW_REGISTRY", "/etc/auto-review/legacy"} {
		if strings.Contains(text, obsolete) {
			t.Errorf("docker-compose.yml still references v1 %q", obsolete)
		}
	}

	var compose struct {
		Services map[string]struct {
			Init        bool     `yaml:"init"`
			ReadOnly    bool     `yaml:"read_only"`
			SecurityOpt []string `yaml:"security_opt"`
			CapDrop     []string `yaml:"cap_drop"`
			CapAdd      []string `yaml:"cap_add"`
			Volumes     []string `yaml:"volumes"`
			Tmpfs       []string `yaml:"tmpfs"`
		} `yaml:"services"`
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal([]byte(text), &compose); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}
	if len(compose.Services) == 0 {
		t.Fatalf("docker-compose.yml defines no services")
	}
	if len(compose.Volumes) != len(namedVolumes) {
		t.Fatalf("top-level volumes = %v, want %v", compose.Volumes, namedVolumes)
	}
	for _, vol := range namedVolumes {
		if _, ok := compose.Volumes[vol]; !ok {
			t.Errorf("top-level volumes missing %q", vol)
		}
	}

	svc, ok := compose.Services["auto-review"]
	if !ok {
		for _, v := range compose.Services {
			svc = v
			break
		}
	}
	if !svc.Init {
		t.Errorf("service init must be true")
	}
	if !svc.ReadOnly {
		t.Errorf("service read_only must be true")
	}
	if !slices.Contains(svc.SecurityOpt, "no-new-privileges:true") {
		t.Errorf("security_opt missing no-new-privileges:true: %v", svc.SecurityOpt)
	}
	if !slices.Contains(svc.CapDrop, "ALL") {
		t.Errorf("cap_drop missing ALL: %v", svc.CapDrop)
	}
	for _, capName := range []string{"SETUID", "SETGID"} {
		if !slices.Contains(svc.CapAdd, capName) {
			t.Errorf("cap_add missing %q: %v", capName, svc.CapAdd)
		}
	}

	mounted := map[string]bool{}
	for _, mount := range svc.Volumes {
		source := strings.TrimSpace(strings.SplitN(mount, ":", 2)[0])
		if !slices.Contains(namedVolumes, source) {
			t.Errorf("disallowed or host bind mount in docker-compose.yml: %q", mount)
		}
		mounted[source] = true
	}
	for _, vol := range namedVolumes {
		if !mounted[vol] {
			t.Errorf("service volumes missing named volume %q", vol)
		}
	}

	tmpfsTargets := map[string]bool{}
	for _, entry := range svc.Tmpfs {
		tmpfsTargets[strings.TrimSpace(strings.SplitN(entry, ":", 2)[0])] = true
	}
	for _, target := range expectedTmpfsTargets {
		if !tmpfsTargets[target] {
			t.Errorf("missing expected tmpfs target %q; got %v", target, svc.Tmpfs)
		}
	}
}

func TestV2RequirementsUntouched(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "v2-requirements.md"))
	if err != nil {
		t.Fatalf("read docs/v2-requirements.md: %v", err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != expectedRequirementsSHA256 {
		t.Fatalf("docs/v2-requirements.md sha256 = %s, want %s", got, expectedRequirementsSHA256)
	}
}

func TestDocsCleanAndAlignedWithV2(t *testing.T) {
	root := repoRoot(t)
	readmePath := filepath.Join(root, "README.md")
	archPath := filepath.Join(root, "docs", "architecture.md")
	opsPath := filepath.Join(root, "docs", "operations.md")

	for _, p := range []string{readmePath, archPath, opsPath} {
		text := readCleanUTF8LF(t, p)
		findings, err := scan.ScanTree(p, nil)
		if err != nil {
			t.Fatalf("ScanTree(%s): %v", p, err)
		}
		if len(findings) != 0 {
			t.Errorf("scan findings in %s: %v", filepath.Base(p), findings)
		}
		for _, obsolete := range staleV1DocRefs {
			if strings.Contains(text, obsolete) {
				t.Errorf("%s still references stale v1 item %q", filepath.Base(p), obsolete)
			}
		}
	}

	readme := readCleanUTF8LF(t, readmePath)
	for _, tok := range []string{
		"10001", "10002", "bwrap", "reviewer.sb", "config.yaml",
		"github-app", "github-pat", "github-issues", "linear", "claude-code", "agy",
	} {
		if !strings.Contains(readme, tok) {
			t.Errorf("README.md missing v2 detail %q", tok)
		}
	}

	arch := readCleanUTF8LF(t, archPath)
	for _, tok := range []string{
		"10001", "10002", "bwrap", "reviewer.sb", "config.yaml",
		"Forge", "Tracker", "Harness", "secret set", "secret import", ".git",
	} {
		if !strings.Contains(arch, tok) {
			t.Errorf("docs/architecture.md missing v2 detail %q", tok)
		}
	}
	if !strings.Contains(arch, "docker.sock") && !strings.Contains(strings.ToLower(arch), "docker socket") {
		t.Errorf("docs/architecture.md must document docker.sock exclusion")
	}

	ops := readCleanUTF8LF(t, opsPath)
	for _, tok := range []string{
		"config.yaml", "secret set", "secret import",
		"repo add", "repo pause", "repo resume", "repo list",
		"daemon", "tick", "status", "health", "check", "probe", "vps", "docker",
	} {
		if !strings.Contains(ops, tok) {
			t.Errorf("docs/operations.md missing v2 detail %q", tok)
		}
	}
}
