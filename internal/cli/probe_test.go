package cli_test

import (
	"bytes"
	"encoding/json"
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
		for _, tok := range []string{"probe ok", "prompts=", "sandbox_profile_bytes=", "diff"} {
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
			OK                  bool `json:"ok"`
			Prompts             int  `json:"prompts"`
			SandboxProfileBytes int  `json:"sandbox_profile_bytes"`
			DiffOK              bool `json:"diff_ok"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON from probe --json: %v (raw=%q)", err, stdout.String())
		}
		if !payload.OK || payload.Prompts < 6 || payload.SandboxProfileBytes <= 0 || !payload.DiffOK {
			t.Fatalf("unexpected probe --json payload: %+v", payload)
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
