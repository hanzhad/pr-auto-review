package cli_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func shortSockDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatalf("MkdirTemp /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func prepFakeBwrap(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		return
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return
	}
	binDir := t.TempDir()
	bwrapPath := filepath.Join(binDir, "bwrap")
	script := "#!/bin/sh\nwhile [ \"$#\" -gt 0 ]; do\n  if [ \"$1\" = \"--\" ]; then shift; break; fi\n  shift\ndone\nif [ \"${4:-}\" = \"bwrap-probe\" ]; then\n  exit 0\nfi\nexec \"$@\"\n"
	if err := os.WriteFile(bwrapPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bwrap: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func assertScrubbed(t *testing.T, raw string, strip []string, secrets ...string) {
	t.Helper()
	clean := raw
	for _, p := range strip {
		if p != "" {
			clean = strings.ReplaceAll(clean, p, "<dir>")
		}
	}
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(raw, sec) {
			t.Fatalf("output leaked raw secret")
		}
		sum := sha256.Sum256([]byte(sec))
		digest := hex.EncodeToString(sum[:])
		if strings.Contains(clean, digest) || strings.Contains(clean, digest[:16]) {
			t.Fatalf("output leaked secret digest")
		}
		if len(sec) >= 25 && strings.Contains(clean, strconv.Itoa(len(sec))) {
			t.Fatalf("output leaked secret length %d: %q", len(sec), clean)
		}
	}
}

func writeDaemonCLIConfig(t *testing.T, path, rtDir, baseURL, interval string) {
	t.Helper()
	extra := ""
	if baseURL != "" {
		extra = fmt.Sprintf("    base_url: %q\n", baseURL)
	}
	cfg := fmt.Sprintf(`version: 2
interval: %q
concurrency: 1
slots_per_tick: 1
secrets:
  mode: ram
  runtime_dir: %q
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
%s  claude:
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
`, interval, rtDir, extra)
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

type ndjsonEventWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	partial []byte
	ch      chan daemon.Event
}

func newNDJSONEventWriter() *ndjsonEventWriter {
	return &ndjsonEventWriter{ch: make(chan daemon.Event, 64)}
}

func (w *ndjsonEventWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	w.partial = append(w.partial, p...)
	for {
		idx := bytes.IndexByte(w.partial, '\n')
		if idx < 0 {
			break
		}
		line := bytes.TrimSpace(w.partial[:idx])
		w.partial = w.partial[idx+1:]
		if len(line) == 0 {
			continue
		}
		var ev daemon.Event
		if json.Unmarshal(line, &ev) == nil && ev.Event != "" {
			select {
			case w.ch <- ev:
			default:
			}
		}
	}
	return len(p), nil
}

func (w *ndjsonEventWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func waitNDJSONEvent(t *testing.T, w *ndjsonEventWriter, name string, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-w.ch:
			if ev.Event == name {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s NDJSON event (out=%q)", name, w.String())
		}
	}
}

func TestRunDaemonHelpFlagsAndErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := cli.RunDaemon([]string{"--help"}, &out, &errBuf); code != 0 {
		t.Fatalf("RunDaemon --help code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	for _, tok := range []string{"daemon", "--config", "--runtime-dir", "--interval", "--vps-secrets", "--json"} {
		if !strings.Contains(out.String(), tok) {
			t.Fatalf("daemon --help missing %q: %q", tok, out.String())
		}
	}

	dir := t.TempDir()
	symTarget := filepath.Join(dir, "real-rt")
	if err := os.Mkdir(symTarget, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	symRT := filepath.Join(dir, "sym-rt")
	if err := os.Symlink(symTarget, symRT); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	writeDaemonCLIConfig(t, cfgPath, filepath.Join(dir, "rt"), "", "1h")

	cases := []struct {
		name string
		args []string
	}{
		{"unknown-flag", []string{"--bogus", "--json"}},
		{"unexpected-positional", []string{"extra", "--json"}},
		{"missing-explicit-config", []string{"--config", filepath.Join(dir, "missing.yaml"), "--json"}},
		{"invalid-interval", []string{"--config", cfgPath, "--interval", "not-a-dur", "--json"}},
		{"symlink-runtime-dir", []string{"--config", cfgPath, "--runtime-dir", symRT, "--json"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sOut, sErr bytes.Buffer
			code := cli.RunDaemon(tc.args, &sOut, &sErr)
			assertJSONErrorEnvelope(t, code, sOut.String())
		})
	}
}

func TestRunDaemonContextNDJSONEventsReloadAndCleanup(t *testing.T) {
	base := shortSockDir(t, "ar-dcli-*")
	rtDir := filepath.Join(base, "rt")
	matRoot := filepath.Join(base, "material")
	cloneRoot := filepath.Join(base, "clones")
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", matRoot)
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)

	cfgPath := filepath.Join(base, "config.yaml")
	writeDaemonCLIConfig(t, cfgPath, filepath.Join(base, "ignored-rt"), "", "1h")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	evBuf := newNDJSONEventWriter()
	var errBuf syncBuf
	done := make(chan int, 1)
	go func() {
		done <- cli.RunDaemonContext(ctx, []string{
			"--config", cfgPath,
			"--runtime-dir", rtDir,
			"--interval", "40ms",
			"--json",
		}, evBuf, &errBuf)
	}()

	hasEvent := func(name string) bool {
		for _, line := range strings.Split(strings.TrimSpace(evBuf.String()), "\n") {
			if line == "" {
				continue
			}
			var ev daemon.Event
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == name {
				return true
			}
		}
		return false
	}

	waitNDJSONEvent(t, evBuf, "daemon.ready", 5*time.Second)
	if !daemon.IsRunning(rtDir) {
		t.Fatalf("daemon not running after daemon.ready (out=%q err=%q)", evBuf.String(), errBuf.String())
	}
	waitNDJSONEvent(t, evBuf, "tick.done", 5*time.Second)

	sockPath := filepath.Join(rtDir, "control.sock")
	info, err := os.Lstat(sockPath)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected control.sock info=%v err=%v", info, err)
	}

	// Trigger config.reload_error with an embedded secret-like token and verify scrubbing.
	leakTok := "gh" + "p_" + strings.Repeat("Reload9X", 5)
	if err := os.WriteFile(cfgPath, []byte("version: 2\nbad_"+leakTok+": true\n"), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	waitNDJSONEvent(t, evBuf, "config.reload_error", 5*time.Second)
	writeDaemonCLIConfig(t, cfgPath, rtDir, "", "1h")

	cancel()
	exitTimer := time.NewTimer(5 * time.Second)
	defer exitTimer.Stop()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("RunDaemonContext exited %d (out=%q err=%q)", code, evBuf.String(), errBuf.String())
		}
	case <-exitTimer.C:
		t.Fatal("timed out waiting for RunDaemonContext exit")
	}

	if !hasEvent("daemon.stop") {
		t.Fatalf("expected daemon.stop event in NDJSON stream: %s", evBuf.String())
	}
	for _, want := range []string{"daemon.ready", "tick.start", "tick.done", "config.reload_error", "daemon.stop"} {
		if !hasEvent(want) {
			t.Fatalf("missing NDJSON event %q in %s", want, evBuf.String())
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(evBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var ev daemon.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
	}
	assertScrubbed(t, evBuf.String()+errBuf.String(), []string{base}, leakTok)

	if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control.sock not removed on shutdown: %v", err)
	}
	if daemon.IsRunning(rtDir) {
		t.Fatal("daemon.IsRunning = true after shutdown")
	}
	lock, err := scheduler.AcquireDaemonLock(rtDir)
	if err != nil {
		t.Fatalf("daemon.lock not released on shutdown: %v", err)
	}
	_ = lock.Close()
}

func TestCLIDelegationWithLiveDaemon(t *testing.T) {
	prepFakeBwrap(t)

	base := shortSockDir(t, "ar-del-*")
	_ = os.Chmod(base, 0o755)
	rtDir := filepath.Join(base, "rt")
	daemonClones := filepath.Join(base, "d-clones")
	cliClones := filepath.Join(base, "c-clones")
	matRoot := filepath.Join(base, "material")
	t.Setenv("AUTO_REVIEW_RUNTIME_DIR", rtDir)
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", cliClones)
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", matRoot)

	const (
		headSHA = "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111"
		oldSHA  = "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"
	)
	patTok := "gh" + "p_" + strings.Repeat("DelegPat7", 5)
	impTok := "sk-" + "ant-" + strings.Repeat("DelegImp8", 3)

	cleanBody, _ := prompt.FormatReviewWithMark("ok", headSHA, model.Verdict{Kind: model.VerdictClean}, 1700000001)
	findingsBody, _ := prompt.FormatReviewWithMark("bad", headSHA, model.Verdict{Kind: model.VerdictFindings, Findings: 2}, 1700000002)
	staleBody, _ := prompt.FormatReviewWithMark("old", oldSHA, model.Verdict{Kind: model.VerdictClean}, 1700000000)

	var checkMode atomic.Value
	checkMode.Store("clean")
	var verifyNewHits, verifyMissingHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+patTok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
		case "/repos/acme/api":
			_, _ = w.Write([]byte(`{"full_name":"acme/api"}`))
		case "/repos/acme/newrepo":
			verifyNewHits.Add(1)
			_, _ = w.Write([]byte(`{"full_name":"acme/newrepo"}`))
		case "/repos/acme/missing":
			verifyMissingHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/repos/acme/api/pulls":
			_, _ = w.Write([]byte(`[]`))
		case "/repos/acme/api/pulls/7":
			if checkMode.Load() == "error" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{"number":7,"title":"PR","body":"","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev"},"head":{"sha":%q,"ref":"f/7"},"base":{"ref":"v2"},"labels":[],"assignees":[]}`, headSHA)))
		case "/repos/acme/api/pulls/7/reviews":
			switch checkMode.Load() {
			case "clean":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":1,"user":{"login":"alice"},"commit_id":%q,"state":"APPROVED","body":%q}]`, headSHA, cleanBody)))
			case "findings":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":2,"user":{"login":"alice"},"commit_id":%q,"state":"REQUEST_CHANGES","body":%q}]`, headSHA, findingsBody)))
			case "stale":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":3,"user":{"login":"alice"},"commit_id":%q,"state":"APPROVED","body":%q}]`, oldSHA, staleBody)))
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(base, "config.yaml")
	writeDaemonCLIConfig(t, cfgPath, rtDir, srv.URL, "1h")

	evCh := make(chan daemon.Event, 16)
	d, err := daemon.New(daemon.Options{
		ConfigPath:     cfgPath,
		ConfigExplicit: true,
		RuntimeDir:     rtDir,
		MaterialRoot:   matRoot,
		CloneRoot:      daemonClones,
		Store:          secret.NewMemoryStore(),
		AvailMemoryMB:  func() (int, bool) { return 8192, true },
		ReviewFunc:     func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
		OnEvent: func(ev daemon.Event) {
			select {
			case evCh <- ev:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-runDone
	})

	select {
	case ev := <-evCh:
		if ev.Event != "daemon.ready" {
			for ev.Event != "daemon.ready" {
				ev = <-evCh
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon.ready")
	}

	// 1. Secret set + import delegate over control.sock into daemon RAM MemoryStore (zero host disk writes on overlay /tmp).
	var out, errBuf bytes.Buffer
	if code := cli.RunSecret([]string{"set", "gh-pat", "--config", cfgPath, "--json"}, strings.NewReader(patTok+"\r\n"), &out, &errBuf); code != 0 {
		t.Fatalf("secret set via control.sock failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if ok, _ := decodeJSONObject(t, out.String())["ok"].(bool); !ok {
		t.Fatalf("secret set expected ok=true, got %q", out.String())
	}
	assertScrubbed(t, out.String()+errBuf.String(), []string{base}, patTok)

	out.Reset()
	errBuf.Reset()
	impJSON, _ := json.Marshal(map[string]string{"extra-tok": impTok})
	if code := cli.RunSecret([]string{"import", "--format", "json", "--config", cfgPath, "--json"}, bytes.NewReader(impJSON), &out, &errBuf); code != 0 {
		t.Fatalf("secret import via control.sock failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	assertScrubbed(t, out.String()+errBuf.String(), []string{base}, patTok, impTok)
	if !secret.IsTmpfs(rtDir) {
		if _, err := os.Lstat(filepath.Join(rtDir, "secrets")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected zero disk secrets on non-tmpfs runtime_dir, stat err=%v", err)
		}
	}

	// Verify secret.status RPC sees both secrets present in daemon RAM.
	client, err := daemon.Dial(ctx, rtDir)
	if err != nil {
		t.Fatalf("daemon.Dial: %v", err)
	}
	var secSt struct {
		Secrets []secret.Status `json:"secrets"`
	}
	if err := client.Call(ctx, "secret.status", map[string]any{"names": []string{"gh-pat", "extra-tok", "absent"}}, &secSt); err != nil {
		_ = client.Close()
		t.Fatalf("secret.status: %v", err)
	}
	_ = client.Close()
	if len(secSt.Secrets) != 3 || secSt.Secrets[0].Readiness != secret.ReadyPresent || secSt.Secrets[1].Readiness != secret.ReadyPresent || secSt.Secrets[2].Readiness != secret.ReadyMissing {
		t.Fatalf("unexpected secret.status: %+v", secSt.Secrets)
	}

	// 2. health (--json and text) reads daemon's RAM MemoryStore via control.sock.
	out.Reset()
	errBuf.Reset()
	if code := cli.RunHealth([]string{"--config", cfgPath, "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("health --json failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	var hp struct {
		OK      bool            `json:"ok"`
		Secrets []secret.Status `json:"secrets"`
		Forges  []struct {
			Profile string `json:"profile"`
			OK      bool   `json:"ok"`
			Login   string `json:"login"`
		} `json:"forges"`
	}
	if err := json.Unmarshal(out.Bytes(), &hp); err != nil || !hp.OK || len(hp.Forges) != 1 || !hp.Forges[0].OK || hp.Forges[0].Login != "alice" {
		t.Fatalf("unexpected delegated health JSON: err=%v payload=%+v raw=%q", err, hp, out.String())
	}
	assertScrubbed(t, out.String()+errBuf.String(), []string{base}, patTok, impTok)

	out.Reset()
	errBuf.Reset()
	if code := cli.RunHealth([]string{"--config", cfgPath}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "alice") {
		t.Fatalf("health text failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	assertScrubbed(t, out.String()+errBuf.String(), []string{base}, patTok, impTok)

	// 3. status (--json and text) delegates over control.sock.
	for _, args := range [][]string{{"--config", cfgPath, "--json"}, {"--config", cfgPath}} {
		out.Reset()
		errBuf.Reset()
		if code := cli.RunStatus(args, &out, &errBuf); code != 0 {
			t.Fatalf("status %v failed code=%d out=%q err=%q", args, code, out.String(), errBuf.String())
		}
	}

	// 4. probe (--json and text) delegates to daemon's CloneRoot instead of CLI's cliClones.
	out.Reset()
	errBuf.Reset()
	if code := cli.RunProbe([]string{"--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("probe --json failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if got := decodeJSONObject(t, out.String())["clone_root"]; got != daemonClones {
		t.Fatalf("probe --json clone_root = %v, want %q (must delegate to daemon)", got, daemonClones)
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.RunProbe(nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), daemonClones) {
		t.Fatalf("probe text failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 5. tick (--json and text) delegates tick.run instead of failing on daemon.lock.
	for _, args := range [][]string{{"--config", cfgPath, "--json"}, {"--config", cfgPath}} {
		out.Reset()
		errBuf.Reset()
		if code := cli.RunTick(args, &out, &errBuf); code != 0 {
			t.Fatalf("tick %v failed while daemon running (code=%d out=%q err=%q)", args, code, out.String(), errBuf.String())
		}
	}

	// 6. check (--json and text) delegates check.run and preserves exit codes 0, 2, 3, 1.
	checkCases := []struct {
		mode     string
		wantCode int
	}{
		{"clean", 0},
		{"unreviewed", 2},
		{"stale", 2},
		{"findings", 3},
		{"error", 1},
	}
	for _, tc := range checkCases {
		checkMode.Store(tc.mode)
		out.Reset()
		errBuf.Reset()
		code := cli.RunCheck([]string{"acme/api", "7", "--config", cfgPath, "--json"}, &out, &errBuf)
		if code != tc.wantCode {
			t.Fatalf("check %s --json code=%d, want %d (out=%q err=%q)", tc.mode, code, tc.wantCode, out.String(), errBuf.String())
		}
		assertScrubbed(t, out.String()+errBuf.String(), []string{base, headSHA, oldSHA}, patTok, impTok)
		if tc.wantCode != 1 {
			out.Reset()
			errBuf.Reset()
			if c := cli.RunCheck([]string{"acme/api", "7", "--config", cfgPath}, &out, &errBuf); c != tc.wantCode {
				t.Fatalf("check %s text code=%d, want %d (out=%q)", tc.mode, c, tc.wantCode, out.String())
			}
		}
	}

	// 7. repo add delegates repo.verify over control.sock unless --no-verify is set.
	out.Reset()
	errBuf.Reset()
	if code := cli.RunRepo([]string{"add", "acme/newrepo", "--config", cfgPath, "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("repo add acme/newrepo failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if verifyNewHits.Load() == 0 {
		t.Fatal("expected repo add without --no-verify to hit forge via daemon repo.verify")
	}

	out.Reset()
	errBuf.Reset()
	code := cli.RunRepo([]string{"add", "acme/missing", "--config", cfgPath, "--json"}, &out, &errBuf)
	assertJSONErrorEnvelope(t, code, out.String())
	if verifyMissingHits.Load() == 0 {
		t.Fatal("expected repo add acme/missing to attempt daemon repo.verify")
	}

	beforeNoVerify := verifyMissingHits.Load()
	out.Reset()
	errBuf.Reset()
	if code := cli.RunRepo([]string{"add", "acme/missing", "--no-verify", "--config", cfgPath, "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("repo add --no-verify failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if verifyMissingHits.Load() != beforeNoVerify {
		t.Fatal("repo add --no-verify must not call daemon repo.verify")
	}
}

func TestCLIRPCMethodRoutingWithControlSock(t *testing.T) {
	base := shortSockDir(t, "ar-rpc-*")
	rtDir := filepath.Join(base, "rt")
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		t.Fatalf("MkdirAll rtDir: %v", err)
	}
	t.Setenv("AUTO_REVIEW_RUNTIME_DIR", rtDir)

	cfgPath := filepath.Join(base, "config.yaml")
	writeDaemonCLIConfig(t, cfgPath, rtDir, "", "1h")

	var mu sync.Mutex
	var methods []string
	ln, err := net.Listen("unix", filepath.Join(rtDir, "control.sock"))
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()
	_ = os.Chmod(filepath.Join(rtDir, "control.sock"), 0o600)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				dec := json.NewDecoder(c)
				enc := json.NewEncoder(c)
				for {
					var req struct {
						ID     int64           `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if dec.Decode(&req) != nil {
						return
					}
					mu.Lock()
					methods = append(methods, req.Method)
					mu.Unlock()
					var res any
					switch req.Method {
					case "status.get":
						res = model.StatusSnapshot{Phase: "idle", IntervalS: 60}
					case "health.get":
						res = map[string]any{"ok": true, "mode": "ram", "runtime_dir": rtDir, "secrets": []secret.Status{}, "forges": []any{}}
					case "probe.run":
						res = map[string]any{"ok": true, "clone_root": "/tmp/rpc-clones", "material_root": "/tmp/rpc-mat", "sandbox_ok": true, "sandbox_mode": "container"}
					case "tick.run":
						res = model.StatusSnapshot{Phase: "idle", IntervalS: 60}
					case "check.run":
						res = map[string]any{"ok": true, "repo": "acme/api", "pr": 7, "head_sha": "abc", "reviewed": true, "verdict": "clean", "findings": 0, "stale": false, "review_sha": "abc"}
					case "repo.verify":
						res = map[string]any{"ok": true, "repo": "acme/rpc"}
					case "secret.set":
						res = map[string]any{"ok": true, "name": "k1"}
					case "secret.import":
						res = map[string]any{"ok": true, "count": 1}
					default:
						res = map[string]any{"ok": true}
					}
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
				}
			}(conn)
		}
	}()

	var out, errBuf bytes.Buffer
	checks := []struct {
		wantMethod string
		call       func() int
	}{
		{"status.get", func() int { return cli.RunStatus([]string{"--config", cfgPath, "--json"}, &out, &errBuf) }},
		{"health.get", func() int { return cli.RunHealth([]string{"--config", cfgPath, "--json"}, &out, &errBuf) }},
		{"probe.run", func() int { return cli.RunProbe([]string{"--json"}, &out, &errBuf) }},
		{"tick.run", func() int { return cli.RunTick([]string{"--config", cfgPath, "--json"}, &out, &errBuf) }},
		{"check.run", func() int {
			return cli.RunCheck([]string{"acme/api", "7", "--config", cfgPath, "--json"}, &out, &errBuf)
		}},
		{"repo.verify", func() int {
			return cli.RunRepo([]string{"add", "acme/rpc", "--config", cfgPath, "--json"}, &out, &errBuf)
		}},
		{"secret.set", func() int {
			return cli.RunSecret([]string{"set", "k1", "--config", cfgPath, "--json"}, strings.NewReader("val1\n"), &out, &errBuf)
		}},
		{"secret.import", func() int {
			return cli.RunSecret([]string{"import", "--format", "env", "--config", cfgPath, "--json"}, strings.NewReader("k2=val2\n"), &out, &errBuf)
		}},
	}
	for _, tc := range checks {
		out.Reset()
		errBuf.Reset()
		if code := tc.call(); code != 0 {
			t.Fatalf("%s exited %d (out=%q err=%q)", tc.wantMethod, code, out.String(), errBuf.String())
		}
	}
	mu.Lock()
	gotMethods := append([]string(nil), methods...)
	mu.Unlock()
	for _, tc := range checks {
		if !slices.Contains(gotMethods, tc.wantMethod) {
			t.Fatalf("expected RPC method %q in %v", tc.wantMethod, gotMethods)
		}
	}
}

func TestContainerWithoutCapSetUIDFailFastAndDelegate(t *testing.T) {
	capCases := []struct {
		name   string
		status string
		want   bool
	}{
		{"container_default", "CapEff:\t00000000a80425fb\n", true},
		{"setuid_setgid_only", "CapEff:\t00000000000000c0\n", true},
		{"setgid_only", "CapEff:\t0000000000000040\n", false},
		{"zero_caps", "CapEff:\t0000000000000000\n", false},
		{"missing_capeff", "Uid:\t10001\n", false},
		{"invalid_hex", "CapEff:\tzzzz\n", false},
	}
	for _, tc := range capCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cli.ParseCapEffSetUID(tc.status); got != tc.want {
				t.Fatalf("ParseCapEffSetUID(%q) = %v, want %v", tc.status, got, tc.want)
			}
		})
	}

	base := shortSockDir(t, "ar-cap-*")
	rtDir := filepath.Join(base, "rt")
	matRoot := filepath.Join(base, "material")
	cloneRoot := filepath.Join(base, "clones")
	t.Setenv("AUTO_REVIEW_RUNTIME_DIR", rtDir)
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", matRoot)
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)

	cfgPath := filepath.Join(base, "config.yaml")
	writeDaemonCLIConfig(t, cfgPath, rtDir, "", "1h")

	noCapOpts := cli.ContainerCapOptions{
		InsideContainer: func() bool { return true },
		HasCapSetUID:    func() bool { return false },
	}

	// Daemon stopped + no CAP_SETUID: tick and probe fail fast with actionable error.
	for _, fn := range []struct {
		name string
		run  func(*bytes.Buffer, *bytes.Buffer) int
	}{
		{"tick", func(o, e *bytes.Buffer) int {
			return cli.RunTickWith([]string{"--config", cfgPath, "--json"}, o, e, noCapOpts)
		}},
		{"probe", func(o, e *bytes.Buffer) int { return cli.RunProbeWith([]string{"--json"}, o, e, noCapOpts) }},
	} {
		var out, errBuf bytes.Buffer
		code := fn.run(&out, &errBuf)
		assertJSONErrorEnvelope(t, code, out.String())
		msg := strings.ToLower(decodeJSONObject(t, out.String())["error"].(string))
		if !strings.Contains(msg, "daemon") && !strings.Contains(msg, "cap_setuid") {
			t.Fatalf("%s expected actionable daemon/CAP_SETUID error, got %q", fn.name, msg)
		}
	}

	// Daemon running + no CAP_SETUID: tick and probe delegate over control.sock and succeed.
	prepFakeBwrap(t)
	evCh := make(chan daemon.Event, 8)
	d, err := daemon.New(daemon.Options{
		ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, MaterialRoot: matRoot, CloneRoot: cloneRoot,
		Store: secret.NewMemoryStore(), AvailMemoryMB: func() (int, bool) { return 8192, true },
		OnEvent: func(ev daemon.Event) {
			select {
			case evCh <- ev:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-runDone
	})
	select {
	case ev := <-evCh:
		for ev.Event != "daemon.ready" {
			ev = <-evCh
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon.ready")
	}

	var out, errBuf bytes.Buffer
	if code := cli.RunTickWith([]string{"--config", cfgPath, "--json"}, &out, &errBuf, noCapOpts); code != 0 {
		t.Fatalf("RunTickWith delegated failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.RunProbeWith([]string{"--json"}, &out, &errBuf, noCapOpts); code != 0 {
		t.Fatalf("RunProbeWith delegated failed code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
}
