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

func TestRunProbeSandboxRunSelfCheck(t *testing.T) {
	stickyTmp, err := os.MkdirTemp("", "auto-review-sticky-*")
	if err != nil {
		t.Fatalf("mkdtemp stickyTmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stickyTmp) })
	if err := os.Chmod(stickyTmp, os.ModeSticky|0o777); err != nil {
		t.Fatalf("chmod stickyTmp: %v", err)
	}
	t.Setenv("TMPDIR", stickyTmp)
	base := t.TempDir()
	_ = os.Chmod(base, 0o755)
	matRoot := filepath.Join(base, "material")
	cloneRoot := filepath.Join(base, "clones")
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", matRoot)
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)

	if os.Geteuid() != 0 {
		if _, err := os.Stat("/.dockerenv"); err != nil {
			binDir := t.TempDir()
			bwrapPath := filepath.Join(binDir, "bwrap")
			script := "#!/bin/sh\nwhile [ \"$#\" -gt 0 ]; do\n  if [ \"$1\" = \"--\" ]; then shift; break; fi\n  shift\ndone\nif [ \"${4:-}\" = \"bwrap-probe\" ]; then\n  exit 0\nfi\nexec \"$@\"\n"
			if err := os.WriteFile(bwrapPath, []byte(script), 0o755); err != nil {
				t.Fatalf("write fake bwrap: %v", err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
	}

	var stdout, stderr bytes.Buffer
	code := cli.RunProbe([]string{"--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("RunProbe --json exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", stderr.String())
	}
	var payload struct {
		OK           bool   `json:"ok"`
		SandboxOK    bool   `json:"sandbox_ok"`
		SandboxMode  string `json:"sandbox_mode"`
		MaterialRoot string `json:"material_root"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal probe JSON: %v (raw=%q)", err, stdout.String())
	}
	if !payload.OK || !payload.SandboxOK || payload.MaterialRoot != matRoot || strings.TrimSpace(payload.SandboxMode) == "" {
		t.Fatalf("unexpected probe --json payload: %+v", payload)
	}

	entries, err := os.ReadDir(matRoot)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", matRoot, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected materialRoot %q to be clean after RunProbe, found %d entries", matRoot, len(entries))
	}
	tmpEntries, err := os.ReadDir(stickyTmp)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", stickyTmp, err)
	}
	for _, e := range tmpEntries {
		if strings.HasPrefix(e.Name(), "auto-review-probe-rv-") {
			t.Fatalf("leftover probe rv home %q in %q", e.Name(), stickyTmp)
		}
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.RunProbe(nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("RunProbe text exited %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "sandbox=true") {
		t.Fatalf("expected probe text output to contain sandbox=true, got %q", stdout.String())
	}
}
