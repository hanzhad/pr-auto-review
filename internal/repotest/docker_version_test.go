package repotest_test

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestDockerVersionArgAndLdflagsInDockerfile(t *testing.T) {
	root := repoRoot(t)
	text := readCleanUTF8LF(t, filepath.Join(root, "Dockerfile"))

	runtimeIdx := strings.Index(strings.ToLower(text), "from ubuntu:24.04")
	if runtimeIdx <= 0 {
		t.Fatalf("Dockerfile missing runtime stage from ubuntu:24.04")
	}
	builderStage := text[:runtimeIdx]

	argRe := regexp.MustCompile(`(?m)^ARG\s+VERSION=\S*\s*$`)
	argLoc := argRe.FindStringIndex(builderStage)
	if argLoc == nil {
		t.Errorf("Dockerfile builder stage must declare ARG VERSION=<default>")
	}

	buildRe := regexp.MustCompile(`(?m)^RUN\b[^\n]*\bgo\s+build\b[^\n]*-ldflags=(?:"[^"]*-X\s+main\.version=\$\{VERSION\}[^"]*"|'[^']*-X\s+main\.version=\$\{VERSION\}[^']*')`)
	buildLoc := buildRe.FindStringIndex(builderStage)
	if buildLoc == nil {
		t.Errorf("Dockerfile builder stage go build must pass -X main.version=${VERSION} in -ldflags")
	}
	if argLoc != nil && buildLoc != nil && argLoc[0] > buildLoc[0] {
		t.Errorf("Dockerfile builder stage must declare ARG VERSION= before go build")
	}
}

func TestDockerVersionBuildArgsInReleaseWorkflow(t *testing.T) {
	root := repoRoot(t)
	text := readCleanUTF8LF(t, filepath.Join(root, ".github", "workflows", "release.yml"))

	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string            `yaml:"name"`
				Uses string            `yaml:"uses"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(text), &wf); err != nil {
		t.Fatalf("parse .github/workflows/release.yml: %v", err)
	}

	containerJob, ok := wf.Jobs["container"]
	if !ok {
		t.Fatalf("release.yml missing container job")
	}

	const wantBuildArg = "VERSION=${{ github.ref_name }}"
	var buildPushCount, pushTrueCount, pushFalseCount int
	for _, step := range containerJob.Steps {
		if !strings.HasPrefix(step.Uses, "docker/build-push-action@") {
			continue
		}
		buildPushCount++
		switch strings.TrimSpace(step.With["push"]) {
		case "true":
			pushTrueCount++
		case "false":
			pushFalseCount++
		}

		rawBuildArgs := step.With["build-args"]
		found := false
		for _, line := range strings.Split(rawBuildArgs, "\n") {
			if strings.TrimSpace(line) == wantBuildArg {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("release.yml container step %q must pass build-args containing %q (got %q)", step.Name, wantBuildArg, rawBuildArgs)
		}
	}

	if buildPushCount < 2 {
		t.Fatalf("release.yml container job expected at least 2 docker/build-push-action steps, got %d", buildPushCount)
	}
	if pushTrueCount == 0 || pushFalseCount == 0 {
		t.Errorf("release.yml container job must include both push (got %d) and dry-run (got %d) build-push steps", pushTrueCount, pushFalseCount)
	}
}
