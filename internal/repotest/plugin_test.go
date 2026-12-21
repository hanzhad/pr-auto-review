package repotest_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at %s: %v", root, err)
	}
	return root
}

func readCleanUTF8LF(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("%s must not contain a UTF-8 BOM", path)
	}
	if bytes.ContainsRune(raw, '\r') {
		t.Fatalf("%s must use LF line endings only", path)
	}
	if !utf8.Valid(raw) {
		t.Fatalf("%s must be valid UTF-8", path)
	}
	return string(raw)
}

func TestPluginManifestPureCLI(t *testing.T) {
	root := repoRoot(t)
	manifestPath := filepath.Join(root, "plugin", "plugin.json")
	text := readCleanUTF8LF(t, manifestPath)

	var raw map[string]any
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		t.Fatalf("plugin/plugin.json invalid JSON: %v", err)
	}
	if _, hasMCP := raw["mcpServers"]; hasMCP {
		t.Fatalf("plugin/plugin.json must not declare mcpServers: %s", text)
	}

	var manifest struct {
		Name        string   `json:"name"`
		Version     string   `json:"version"`
		Description string   `json:"description"`
		Skills      []string `json:"skills"`
	}
	if err := json.Unmarshal([]byte(text), &manifest); err != nil {
		t.Fatalf("decode plugin/plugin.json: %v", err)
	}
	if manifest.Name != "pr-auto-review" {
		t.Errorf("plugin name = %q, want %q", manifest.Name, "pr-auto-review")
	}
	if strings.TrimSpace(manifest.Version) == "" {
		t.Errorf("plugin version must be non-empty")
	}
	if strings.TrimSpace(manifest.Description) == "" {
		t.Errorf("plugin description must be non-empty")
	}
	if strings.Contains(strings.ToLower(manifest.Description), "mcp") {
		t.Errorf("plugin description must not reference MCP: %q", manifest.Description)
	}
	if !slices.Contains(manifest.Skills, "./skills/pr-auto-review") {
		t.Errorf("plugin skills = %v, want ./skills/pr-auto-review", manifest.Skills)
	}
}

func TestRemovedMCPConfigAndInstaller(t *testing.T) {
	root := repoRoot(t)
	for _, rel := range []string{
		filepath.Join("plugin", "mcp_config.json"),
		filepath.Join("scripts", "install.py"),
	} {
		path := filepath.Join(root, rel)
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s must not exist (stat err=%v)", rel, err)
		}
	}
}

func TestPluginSkillPureCLISelfDiscovery(t *testing.T) {
	root := repoRoot(t)
	skillPath := filepath.Join(root, "plugin", "skills", "pr-auto-review", "SKILL.md")
	text := readCleanUTF8LF(t, skillPath)
	lower := strings.ToLower(text)

	if !strings.HasPrefix(text, "---\n") {
		t.Fatalf("SKILL.md must begin with YAML frontmatter")
	}
	if !strings.Contains(text, "name: pr-auto-review\n") {
		t.Errorf("SKILL.md frontmatter missing name: pr-auto-review")
	}
	if !strings.Contains(text, "description:") {
		t.Errorf("SKILL.md frontmatter missing description")
	}

	if !strings.Contains(lower, "pull request") {
		t.Errorf("SKILL.md must describe pull request review purpose")
	}
	if !strings.Contains(lower, "when to use") && !strings.Contains(lower, "use this skill") && !strings.Contains(lower, "purpose") {
		t.Errorf("SKILL.md must explain purpose or when to use the skill")
	}
	if !strings.Contains(text, "auto-review") || !strings.Contains(text, "--help") {
		t.Errorf("SKILL.md must instruct CLI self-discovery with auto-review --help")
	}
	for _, boundary := range []string{"secret set", "secret import", "daemon"} {
		if !strings.Contains(text, boundary) {
			t.Errorf("SKILL.md missing safety boundary %q", boundary)
		}
	}
	for _, forbidden := range []string{"auto_review_", "auto-review mcp", "mcp_config.json", "mcpServers", "install.py"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("SKILL.md must not reference removed artifact %q", forbidden)
		}
	}
}
