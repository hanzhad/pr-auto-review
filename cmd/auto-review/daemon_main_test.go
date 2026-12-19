package main_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
)

type syncOutBuf struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	partial []byte
	readyCh chan struct{}
	once    sync.Once
}

func (b *syncOutBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if b.readyCh != nil {
		b.partial = append(b.partial, p...)
		for {
			idx := bytes.IndexByte(b.partial, '\n')
			if idx < 0 {
				break
			}
			line := string(b.partial[:idx])
			b.partial = b.partial[idx+1:]
			if strings.Contains(line, `"daemon.ready"`) {
				b.once.Do(func() { close(b.readyCh) })
			}
		}
	}
	return n, err
}

func (b *syncOutBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func runMainCLI(t *testing.T, bin string, env []string, stdin string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdoutBuf, stderrBuf strings.Builder
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	err := cmd.Run()
	if err == nil {
		return 0, stdoutBuf.String(), stderrBuf.String()
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("exec %v failed: %v", args, err)
	}
	return exitErr.ExitCode(), stdoutBuf.String(), stderrBuf.String()
}

func TestDaemonMainHelpAndErrors(t *testing.T) {
	code, out, errOut := runMainCLI(t, testBinary, nil, "", "--help")
	if code != 0 || !strings.Contains(out+errOut, "daemon") {
		t.Fatalf("root --help missing daemon: code=%d out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = runMainCLI(t, testBinary, nil, "", "daemon", "--help")
	if code != 0 {
		t.Fatalf("daemon --help failed: code=%d out=%q err=%q", code, out, errOut)
	}
	for _, tok := range []string{"--config", "--runtime-dir", "--interval", "--vps-secrets", "--json"} {
		if !strings.Contains(out, tok) {
			t.Fatalf("daemon --help missing %q: %q", tok, out)
		}
	}

	for _, args := range [][]string{
		{"daemon", "--unknown-flag", "--json"},
		{"daemon", "--config", filepath.Join(t.TempDir(), "missing.yaml"), "--json"},
	} {
		c, o, _ := runMainCLI(t, testBinary, nil, "", args...)
		if c == 0 {
			t.Fatalf("expected non-zero exit for %v", args)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(o), &payload); err != nil {
			t.Fatalf("invalid JSON error for %v: %v (out=%q)", args, err, o)
		}
		if ok, exists := payload["ok"].(bool); !exists || ok {
			t.Fatalf("expected ok=false for %v, got %v", args, payload)
		}
	}
}

func TestDaemonMainLifecycleSignalAndCLIDelegation(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "ar-main-d-*")
	if err != nil {
		t.Fatalf("MkdirTemp /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	_ = os.Chmod(base, 0o755)

	rtDir := filepath.Join(base, "rt")
	matRoot := filepath.Join(base, "material")
	cloneRoot := filepath.Join(base, "clones")
	const headSHA = "cccc3333cccc3333cccc3333cccc3333cccc3333"
	patTok := "gh" + "p_" + strings.Repeat("MainDaemon4", 4)
	impTok := "sk-" + "ant-" + strings.Repeat("MainImp5", 3)

	cleanBody, err := prompt.FormatReviewWithMark("ok", headSHA, model.Verdict{Kind: model.VerdictClean}, 1700000000)
	if err != nil {
		t.Fatalf("FormatReviewWithMark: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+patTok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
		case "/repos/acme/api", "/repos/acme/extra":
			_, _ = w.Write([]byte(`{"full_name":"acme/api"}`))
		case "/repos/acme/api/pulls":
			_, _ = w.Write([]byte(`[]`))
		case "/repos/acme/api/pulls/7":
			_, _ = w.Write([]byte(fmt.Sprintf(`{"number":7,"title":"PR","body":"","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev"},"head":{"sha":%q,"ref":"f/7"},"base":{"ref":"v2"},"labels":[],"assignees":[]}`, headSHA)))
		case "/repos/acme/api/pulls/7/reviews":
			_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":1,"user":{"login":"alice"},"commit_id":%q,"state":"APPROVED","body":%q}]`, headSHA, cleanBody)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(base, "config.yaml")
	cfgYAML := fmt.Sprintf(`version: 2
interval: "1h"
concurrency: 1
slots_per_tick: 1
secrets:
  mode: ram
  runtime_dir: %q
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
    base_url: %q
  claude:
    kind: claude-code
defaults:
  forge: github
  forge_auth: pat
  tracker: github-issues
  harness: claude-code
  harness_auth: claude
  model: sonnet
repos:
  - repo: acme/api
`, rtDir, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	env := []string{
		"AUTO_REVIEW_RUNTIME_DIR=" + rtDir,
		"AUTO_REVIEW_MATERIAL_ROOT=" + matRoot,
		"AUTO_REVIEW_CLONE_ROOT=" + cloneRoot,
	}
	if os.Geteuid() != 0 {
		if _, err := os.Stat("/.dockerenv"); err != nil {
			binDir := t.TempDir()
			bwrap := filepath.Join(binDir, "bwrap")
			script := "#!/bin/sh\nwhile [ \"$#\" -gt 0 ]; do\n  if [ \"$1\" = \"--\" ]; then shift; break; fi\n  shift\ndone\nif [ \"${4:-}\" = \"bwrap-probe\" ]; then\n  exit 0\nfi\nexec \"$@\"\n"
			if err := os.WriteFile(bwrap, []byte(script), 0o755); err != nil {
				t.Fatalf("write fake bwrap: %v", err)
			}
			env = append(env, "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
	}

	dOut := syncOutBuf{readyCh: make(chan struct{})}
	var dErr syncOutBuf
	dCmd := exec.Command(testBinary, "daemon", "--config", cfgPath, "--runtime-dir", rtDir, "--interval", "50ms", "--json")
	dCmd.Env = append(os.Environ(), env...)
	dCmd.Stdout = &dOut
	dCmd.Stderr = &dErr
	if err := dCmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- dCmd.Wait() }()
	t.Cleanup(func() {
		if dCmd.Process != nil {
			_ = dCmd.Process.Kill()
		}
	})

	readyTimer := time.NewTimer(5 * time.Second)
	defer readyTimer.Stop()
	select {
	case <-dOut.readyCh:
	case err := <-waitCh:
		t.Fatalf("daemon exited before ready: %v (stdout=%q stderr=%q)", err, dOut.String(), dErr.String())
	case <-readyTimer.C:
		t.Fatalf("timed out waiting for daemon.ready (stdout=%q stderr=%q)", dOut.String(), dErr.String())
	}
	if !daemon.IsRunning(rtDir) {
		t.Fatalf("daemon not running (stdout=%q stderr=%q)", dOut.String(), dErr.String())
	}

	for _, step := range []struct {
		name  string
		stdin string
		args  []string
	}{
		{"secret-set", patTok + "\n", []string{"secret", "set", "gh-pat", "--config", cfgPath, "--json"}},
		{"secret-import", "imp_tok=" + impTok + "\n", []string{"secret", "import", "--format", "env", "--config", cfgPath, "--json"}},
		{"status", "", []string{"status", "--config", cfgPath, "--json"}},
		{"health", "", []string{"health", "--config", cfgPath, "--json"}},
		{"check", "", []string{"check", "acme/api", "7", "--config", cfgPath, "--json"}},
		{"tick", "", []string{"tick", "--config", cfgPath, "--json"}},
		{"repo-add", "", []string{"repo", "add", "acme/extra", "--config", cfgPath, "--json"}},
		{"probe", "", []string{"probe", "--json"}},
	} {
		c, o, e := runMainCLI(t, testBinary, env, step.stdin, step.args...)
		if c != 0 {
			t.Fatalf("%s failed code=%d out=%q err=%q", step.name, c, o, e)
		}
		if strings.Contains(o+e, patTok) || strings.Contains(o+e, impTok) {
			t.Fatalf("%s leaked secret", step.name)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(o), &payload); err != nil || payload["ok"] != true {
			t.Fatalf("%s invalid JSON or ok!=true: err=%v out=%q", step.name, err, o)
		}
	}

	if err := dCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM daemon: %v", err)
	}
	select {
	case err := <-waitCh:
		if err != nil {
			t.Fatalf("daemon exit after SIGTERM: %v (out=%q err=%q)", err, dOut.String(), dErr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon exit after SIGTERM")
	}

	if !strings.Contains(dOut.String(), `"daemon.stop"`) {
		t.Fatalf("daemon stdout missing daemon.stop NDJSON event: %q", dOut.String())
	}
	if strings.Contains(dOut.String()+dErr.String(), patTok) || strings.Contains(dOut.String()+dErr.String(), impTok) {
		t.Fatal("daemon stdout/stderr leaked secret")
	}
	if _, err := os.Lstat(filepath.Join(rtDir, "control.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control.sock still present after shutdown: %v", err)
	}
	lock, err := scheduler.AcquireDaemonLock(rtDir)
	if err != nil {
		t.Fatalf("daemon.lock not released after shutdown: %v", err)
	}
	_ = lock.Close()
}

func TestMainUnprivilegedContainerCapsFailFast(t *testing.T) {
	if cli.ParseCapEffSetUID("CapEff:\t0000000000000000\n") {
		t.Fatal("expected ParseCapEffSetUID=false for zero caps")
	}
	if !cli.ParseCapEffSetUID("CapEff:\t00000000000000c0\n") {
		t.Fatal("expected ParseCapEffSetUID=true for 0xc0")
	}

	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		return
	}

	base, err := os.MkdirTemp("/tmp", "ar-u10001-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	_ = os.Chmod(base, 0o755)

	binCopy := filepath.Join(base, "auto-review")
	src, err := os.Open(testBinary)
	if err != nil {
		t.Fatalf("open testBinary: %v", err)
	}
	dst, err := os.OpenFile(binCopy, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		_ = src.Close()
		t.Fatalf("create binCopy: %v", err)
	}
	_, cpErr := io.Copy(dst, src)
	_ = src.Close()
	_ = dst.Close()
	if cpErr != nil {
		t.Fatalf("copy binary: %v", cpErr)
	}

	rtDir := filepath.Join(base, "rt")
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		t.Fatalf("MkdirAll rtDir: %v", err)
	}
	_ = os.Chown(rtDir, 10001, 10001)

	cfgPath := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", rtDir)), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	for _, args := range [][]string{
		{"tick", "--config", cfgPath, "--json"},
		{"probe", "--json"},
	} {
		cmd := exec.Command(binCopy, args...)
		cmd.Env = append(os.Environ(), "AUTO_REVIEW_RUNTIME_DIR="+rtDir)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: 10001, Gid: 10001, Groups: []uint32{}},
		}
		outBytes, runErr := cmd.CombinedOutput()
		if runErr == nil {
			t.Fatalf("expected non-zero exit for %v without CAP_SETUID, got output=%s", args, outBytes)
		}
		var payload map[string]any
		if err := json.Unmarshal(outBytes, &payload); err != nil {
			t.Fatalf("expected JSON error for %v, got err=%v output=%s", args, err, outBytes)
		}
		errStr := strings.ToLower(fmt.Sprint(payload["error"]))
		if payload["ok"] != false || (!strings.Contains(errStr, "daemon") && !strings.Contains(errStr, "cap_setuid")) {
			t.Fatalf("expected actionable daemon/CAP_SETUID error for %v, got %v", args, payload)
		}
	}
}
