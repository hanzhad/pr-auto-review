package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	assets "github.com/hanzhad/pr-auto-review"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/diff"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

// RunProbe verifies prompt rendering, sandbox profile availability, diff classification, gitops, and sandbox isolation.
func RunProbe(args []string, stdout, stderr io.Writer) int {
	return RunProbeWith(args, stdout, stderr, ContainerCapOptions{})
}

func RunProbeWith(args []string, stdout, stderr io.Writer, caps ContainerCapOptions) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		_, _ = io.WriteString(stdout, "Usage: auto-review probe [--json]\n")
		return 0
	}
	wantJSON := HasJSONFlag(args)
	if err := EnsureOnlyJSONFlag(args); err != nil {
		return Fail(wantJSON, stdout, stderr, err.Error())
	}
	if rtDir := resolveProbeRuntimeDir(); daemon.IsRunning(rtDir) {
		var res struct {
			OK           bool   `json:"ok"`
			CloneRoot    string `json:"clone_root"`
			MaterialRoot string `json:"material_root"`
			SandboxOK    bool   `json:"sandbox_ok"`
			SandboxMode  string `json:"sandbox_mode"`
		}
		if err := callDaemon(rtDir, 30*time.Second, "probe.run", nil, &res); err != nil {
			return Fail(wantJSON, stdout, stderr, secret.NewScrubber().Scrub(err.Error()))
		}
		if wantJSON {
			WriteJSON(stdout, res)
		} else {
			_, _ = fmt.Fprintf(stdout, "probe ok (daemon): clone_root=%s material_root=%s sandbox=%v (%s)\n",
				res.CloneRoot, res.MaterialRoot, res.SandboxOK, res.SandboxMode)
		}
		if !res.OK {
			return 1
		}
		return 0
	}
	if caps.missingSetUID() {
		return Fail(wantJSON, stdout, stderr, "probe inside container without CAP_SETUID requires a running daemon (start 'auto-review daemon' or grant CAP_SETUID)")
	}
	promptCount, err := probePrompts()
	if err != nil {
		return Fail(wantJSON, stdout, stderr, err.Error())
	}
	profileBytes := len(assets.SandboxProfile)
	if strings.TrimSpace(string(assets.SandboxProfile)) == "" {
		return Fail(wantJSON, stdout, stderr, "embedded sandbox profile is empty")
	}
	diffOK, err := probeDiff()
	if err != nil {
		return Fail(wantJSON, stdout, stderr, err.Error())
	}
	cloneRoot, gitOK, err := probeGit()
	if err != nil {
		return Fail(wantJSON, stdout, stderr, err.Error())
	}
	sandboxRes, err := probeSandbox()
	if err != nil {
		return Fail(wantJSON, stdout, stderr, err.Error())
	}
	if wantJSON {
		WriteJSON(stdout, map[string]any{
			"ok": true, "prompts": promptCount, "sandbox_profile_bytes": profileBytes,
			"diff_ok": diffOK, "git_ok": gitOK, "clone_root": cloneRoot,
			"material_root": sandboxRes.MaterialRoot, "sandbox_ok": sandboxRes.SandboxOK, "sandbox_mode": sandboxRes.Mode,
		})
	} else {
		fmt.Fprintf(stdout, "probe ok: prompts=%d sandbox_profile_bytes=%d diff=ok git=ok clone_root=%s material_root=%s sandbox=%v (%s)\n",
			promptCount, profileBytes, cloneRoot, sandboxRes.MaterialRoot, sandboxRes.SandboxOK, sandboxRes.Mode)
	}
	return 0
}

func probeSandbox() (sandbox.ProbeResult, error) {
	res, err := sandbox.Probe(context.Background())
	if err != nil || !res.SandboxOK {
		return res, err
	}
	tmpBase, err := os.MkdirTemp("", "auto-review-probe-run-*")
	if err != nil {
		return sandbox.ProbeResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmpBase) }()
	_ = os.Chmod(tmpBase, 0o755)
	matDir, cl, err := sandbox.PrepareMaterial(tmpBase, res.MaterialRoot)
	if err != nil {
		return sandbox.ProbeResult{}, err
	}
	defer func() { _ = cl() }()
	rvBase, rv := os.TempDir(), filepath.Join("/home", "rv")
	if info, err := os.Lstat(rv); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == 10002 {
			rvBase = rv
		}
	}
	rvHome := filepath.Join(rvBase, fmt.Sprintf("auto-review-probe-rv-%d-%d", os.Getpid(), time.Now().UnixNano()))
	defer func() { _ = os.RemoveAll(rvHome) }()
	runRes, err := sandbox.Run(context.Background(), sandbox.RunRequest{
		WorkDir: matDir, MaterialDir: matDir, HomeDir: rvHome,
		Binary: "/bin/sh", Args: []string{"-c", `cat "$HOME/in.txt" > "$HOME/out.txt"`},
		SeedFiles: map[string]sandbox.SeedFile{"in.txt": {Content: []byte("probe-ok")}}, HarvestFiles: []string{"out.txt"},
	})
	if err != nil || string(runRes.Harvested["out.txt"]) != "probe-ok" {
		return sandbox.ProbeResult{}, fmt.Errorf("sandbox run self-check failed: %v", err)
	}
	return res, nil
}

func probeGit() (string, bool, error) {
	cloneRoot, err := gitops.EnsureCloneRoot(gitops.DefaultCloneRoot())
	if err != nil {
		return "", false, err
	}
	if _, err := exec.LookPath("git"); err != nil {
		return "", false, fmt.Errorf("git binary unavailable: %w", err)
	}
	if out, err := exec.Command("git", "--version").CombinedOutput(); err != nil {
		return "", false, fmt.Errorf("git --version failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	tmpDir, err := os.MkdirTemp("", "auto-review-probe-git-*")
	if err != nil {
		return "", false, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	bareDir := filepath.Join(tmpDir, "remote.git")
	if out, err := exec.Command("git", "init", "--bare", bareDir).CombinedOutput(); err != nil {
		return "", false, fmt.Errorf("git init --bare probe failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if _, err := gitops.Clone(context.Background(), gitops.CloneOptions{
		CloneRoot: filepath.Join(tmpDir, "clones"),
		Repo:      "acme/probe",
		RemoteURL: bareDir,
		Token:     "probe-check",
	}); err != nil {
		return "", false, fmt.Errorf("git clone probe failed: %w", err)
	}
	return cloneRoot, true, nil
}

func probePrompts() (int, error) {
	templates := []string{"guidance", "reading", "plan", "budget", "history", "task"}
	opts := prompt.Options{
		Sentinel: prompt.Sentinel, PR: "1", DiffPath: "pr.diff", MetaPath: "pr.md",
		HistoryPath: "history.md", ReadingPlan: true, ReadingOver: true,
	}
	for _, name := range templates {
		s, err := prompt.Render(name, opts)
		if err != nil || strings.TrimSpace(s) == "" {
			return 0, fmt.Errorf("prompt %s invalid: %v", name, err)
		}
	}
	g, errG := prompt.RenderGuidance(opts)
	t, errT := prompt.RenderTask(opts)
	if errG != nil || errT != nil || strings.TrimSpace(g) == "" || strings.TrimSpace(t) == "" {
		return 0, fmt.Errorf("guidance/task render failed: %v / %v", errG, errT)
	}
	const sha = "0123456789abcdef0123456789abcdef01234567"
	v := model.Verdict{Kind: model.VerdictClean}
	mark := prompt.MachineMark(sha, v, 1)
	_, errM := prompt.FormatMachineMark(mark)
	body, errB := prompt.FormatReviewWithMark("probe", sha, v, 1)
	parsed, errP := prompt.ParseMachineMark(body)
	if errM != nil || errB != nil || errP != nil || parsed.SHA != sha || !prompt.IsAutomatedReview(body) || prompt.FormatReviewFooter("") == "" {
		return 0, fmt.Errorf("machine mark self-check failed")
	}
	return len(templates), nil
}

func probeDiff() (bool, error) {
	const patch = "diff --git a/src/app.go b/src/app.go\n--- a/src/app.go\n+++ b/src/app.go\n@@ -1 +1 @@\n+package main\n" +
		"diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n+example.com/mod v1.0.0 h1:abc\n"
	stripped, dropped := diff.StripGenerated(patch, nil)
	entries := diff.ClassifyPaths(stripped, nil, dropped)
	tokens := diff.CloseReadEstimate(entries)
	needPlan, overBudget := diff.PlanNeeded(entries[0].Lines, len(entries), tokens, 1500, 40, 150000)
	if len(dropped) != 1 || len(entries) != 2 || entries[0].Kind != diff.KindSource ||
		entries[1].Kind != diff.KindGenerated || tokens <= 0 || needPlan || overBudget {
		return false, fmt.Errorf("diff self-check failed")
	}
	return true, nil
}
