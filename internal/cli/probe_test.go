package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/cli"
)

func TestRunProbeTextAndJSON(t *testing.T) {
	t.Run("text", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe(nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("RunProbe text exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
		out := stdout.String()
		for _, tok := range []string{"probe ok", "prompts=", "sandbox_profile_bytes=", "diff", "material_root=", "sandbox"} {
			if !strings.Contains(out, tok) {
				t.Errorf("probe text output missing %q: %q", tok, out)
			}
		}
	})

	t.Run("json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("RunProbe --json exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
		var payload struct {
			OK                  bool   `json:"ok"`
			Prompts             int    `json:"prompts"`
			SandboxProfileBytes int    `json:"sandbox_profile_bytes"`
			DiffOK              bool   `json:"diff_ok"`
			SandboxOK           *bool  `json:"sandbox_ok"`
			MaterialRoot        string `json:"material_root"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON from probe --json: %v (raw=%q)", err, stdout.String())
		}
		if !payload.OK || payload.Prompts < 6 || payload.SandboxProfileBytes <= 0 || !payload.DiffOK ||
			payload.SandboxOK == nil || strings.TrimSpace(payload.MaterialRoot) == "" {
			t.Fatalf("unexpected probe --json payload: %+v", payload)
		}
		if os.Geteuid() == 0 && !*payload.SandboxOK {
			t.Fatalf("expected sandbox_ok=true when running as root in container: %+v", payload)
		}
	})
}

func TestRunProbeErrors(t *testing.T) {
	t.Run("missing_prompt_dir_text", func(t *testing.T) {
		t.Setenv("AUTO_REVIEW_PROMPT_DIR", t.TempDir())
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe(nil, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit when AUTO_REVIEW_PROMPT_DIR is empty")
		}
		if strings.TrimSpace(stderr.String()) == "" {
			t.Fatalf("expected error message on stderr, got empty")
		}
	})

	t.Run("missing_prompt_dir_json", func(t *testing.T) {
		t.Setenv("AUTO_REVIEW_PROMPT_DIR", t.TempDir())
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"--json"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit when AUTO_REVIEW_PROMPT_DIR is empty")
		}
		var payload struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON error output: %v (raw=%q)", err, stdout.String())
		}
		if payload.OK || strings.TrimSpace(payload.Error) == "" {
			t.Fatalf("expected ok=false with error message, got %+v", payload)
		}
	})

	t.Run("unexpected_arg_json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"extra", "--json"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit for unexpected argument")
		}
		var payload struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON error output: %v (raw=%q)", err, stdout.String())
		}
		if payload.OK || strings.TrimSpace(payload.Error) == "" {
			t.Fatalf("expected ok=false with error message, got %+v", payload)
		}
	})
}

func TestRunProbeJSONBoolValues(t *testing.T) {
	t.Run("json_true", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"--json=true"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("RunProbe --json=true exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
		var payload struct {
			OK                  bool `json:"ok"`
			Prompts             int  `json:"prompts"`
			SandboxProfileBytes int  `json:"sandbox_profile_bytes"`
			DiffOK              bool `json:"diff_ok"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON from probe --json=true: %v (raw=%q)", err, stdout.String())
		}
		if !payload.OK || payload.Prompts < 6 || payload.SandboxProfileBytes <= 0 || !payload.DiffOK {
			t.Fatalf("unexpected probe --json=true payload: %+v", payload)
		}
	})

	t.Run("json_false", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"--json=false"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("RunProbe --json=false exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
		out := stdout.String()
		for _, tok := range []string{"probe ok", "prompts=", "sandbox_profile_bytes=", "diff"} {
			if !strings.Contains(out, tok) {
				t.Errorf("probe --json=false text output missing %q: %q", tok, out)
			}
		}
	})
}

func TestRunProbeGitAndCloneRoot(t *testing.T) {
	cloneRoot := filepath.Join(t.TempDir(), "clones")
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", filepath.Join(t.TempDir(), "material"))

	t.Run("text", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe(nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("RunProbe exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		out := stdout.String()
		for _, tok := range []string{"git=", "clone_root="} {
			if !strings.Contains(out, tok) {
				t.Errorf("probe text output missing %q: %q", tok, out)
			}
		}
	})

	t.Run("json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("RunProbe --json exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		var payload struct {
			OK        bool   `json:"ok"`
			GitOK     bool   `json:"git_ok"`
			CloneRoot string `json:"clone_root"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON from probe --json: %v (raw=%q)", err, stdout.String())
		}
		if !payload.OK || !payload.GitOK || payload.CloneRoot != cloneRoot {
			t.Fatalf("unexpected probe git/clone_root payload: %+v (want clone_root=%q)", payload, cloneRoot)
		}
		info, err := os.Lstat(cloneRoot)
		if err != nil {
			t.Fatalf("Lstat cloneRoot: %v", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("unexpected cloneRoot mode/type: %v", info.Mode())
		}
	})
}

func TestRunProbeCloneRootAndGitErrors(t *testing.T) {
	t.Run("symlink_clone_root_rejected", func(t *testing.T) {
		target := t.TempDir()
		link := filepath.Join(t.TempDir(), "clone-link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		t.Setenv("AUTO_REVIEW_CLONE_ROOT", link)

		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"--json"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit when clone root is a symlink")
		}
		var payload struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON error output: %v (raw=%q)", err, stdout.String())
		}
		if payload.OK || strings.TrimSpace(payload.Error) == "" {
			t.Fatalf("expected ok=false with error, got %+v", payload)
		}
	})

	t.Run("missing_git_binary_rejected", func(t *testing.T) {
		t.Setenv("AUTO_REVIEW_CLONE_ROOT", filepath.Join(t.TempDir(), "clones"))
		t.Setenv("PATH", t.TempDir())

		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"--json"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit when git is missing from PATH")
		}
		var payload struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON error output: %v (raw=%q)", err, stdout.String())
		}
		if payload.OK || strings.TrimSpace(payload.Error) == "" {
			t.Fatalf("expected ok=false with error, got %+v", payload)
		}
	})
}

func TestRunProbeSandboxAndMaterialRoot(t *testing.T) {
	materialRoot := filepath.Join(t.TempDir(), "material")
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", materialRoot)

	t.Run("text", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe(nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("RunProbe exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		out := stdout.String()
		for _, tok := range []string{"material_root=", "sandbox"} {
			if !strings.Contains(out, tok) {
				t.Errorf("probe text output missing %q: %q", tok, out)
			}
		}
	})

	t.Run("json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("RunProbe --json exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		var payload struct {
			OK           bool   `json:"ok"`
			SandboxOK    *bool  `json:"sandbox_ok"`
			MaterialRoot string `json:"material_root"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON from probe --json: %v (raw=%q)", err, stdout.String())
		}
		if !payload.OK || payload.SandboxOK == nil || payload.MaterialRoot != materialRoot {
			t.Fatalf("unexpected probe sandbox/material_root payload: %+v (want material_root=%q)", payload, materialRoot)
		}
		if os.Geteuid() == 0 && !*payload.SandboxOK {
			t.Fatalf("expected sandbox_ok=true when running as root in container: %+v", payload)
		}
		info, err := os.Lstat(materialRoot)
		if err != nil {
			t.Fatalf("Lstat materialRoot: %v", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o755 {
			t.Fatalf("unexpected materialRoot mode/type: %v", info.Mode())
		}
	})

	t.Run("symlink_material_root_rejected", func(t *testing.T) {
		target := t.TempDir()
		link := filepath.Join(t.TempDir(), "material-link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", link)

		var stdout, stderr bytes.Buffer
		code := cli.RunProbe([]string{"--json"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit when material root is a symlink")
		}
		var payload struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON error output: %v (raw=%q)", err, stdout.String())
		}
		if payload.OK || strings.TrimSpace(payload.Error) == "" {
			t.Fatalf("expected ok=false with error, got %+v", payload)
		}
	})
}
