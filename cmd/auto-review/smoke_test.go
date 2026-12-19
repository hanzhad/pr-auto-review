package main_test

import (
	"bufio"
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func smokeEnv(t *testing.T, extra ...string) (env []string, rtDir, cloneRoot, matRoot, binDir string) {
	t.Helper()
	base, err := os.MkdirTemp("", "ar-smoke-*")
	if err != nil {
		t.Fatalf("mkdtemp smoke base: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	_ = os.Chmod(base, 0o755)

	rtDir = filepath.Join(base, "rt")
	cloneRoot = filepath.Join(base, "clones")
	matRoot = filepath.Join(base, "material")
	binDir = filepath.Join(base, "bin")
	homeDir := filepath.Join(base, "home")
	xdgDir := filepath.Join(base, "xdg")
	for _, d := range []string{matRoot, binDir, homeDir, xdgDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		t.Fatalf("mkdir rtDir: %v", err)
	}
	if os.Geteuid() != 0 {
		if _, err := os.Stat("/.dockerenv"); err != nil {
			bwrap := filepath.Join(binDir, "bwrap")
			script := "#!/bin/sh\nwhile [ \"$#\" -gt 0 ]; do\n  if [ \"$1\" = \"--\" ]; then shift; break; fi\n  shift\ndone\nif [ \"${4:-}\" = \"bwrap-probe\" ]; then\n  exit 0\nfi\nexec \"$@\"\n"
			if err := os.WriteFile(bwrap, []byte(script), 0o755); err != nil {
				t.Fatalf("write fake bwrap: %v", err)
			}
		}
	}

	overrides := []string{
		"HOME=" + homeDir,
		"XDG_CONFIG_HOME=" + xdgDir,
		"AUTO_REVIEW_CONFIG=",
		"AUTO_REVIEW_RUNTIME_DIR=" + rtDir,
		"AUTO_REVIEW_CLONE_ROOT=" + cloneRoot,
		"AUTO_REVIEW_MATERIAL_ROOT=" + matRoot,
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
	overrides = append(overrides, extra...)
	env = mergeEnv(os.Environ(), overrides...)
	return env, rtDir, cloneRoot, matRoot, binDir
}

func mergeEnv(base []string, overrides ...string) []string {
	idx := map[string]int{}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		idx[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range overrides {
		k, _, _ := strings.Cut(kv, "=")
		if pos, ok := idx[k]; ok {
			out[pos] = kv
		} else {
			idx[k] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

func runSmokeCLI(t *testing.T, env []string, stdin string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(testBinary, args...)
	if len(env) > 0 {
		cmd.Env = env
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

func decodeSmokeJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("invalid JSON %q: %v", raw, err)
	}
	return m
}

func assertSmokeJSONError(t *testing.T, code int, stdout string) {
	t.Helper()
	if code == 0 {
		t.Fatalf("expected non-zero exit code, got 0 (stdout=%q)", stdout)
	}
	m := decodeSmokeJSON(t, stdout)
	ok, exists := m["ok"].(bool)
	if !exists || ok {
		t.Fatalf("expected ok=false in JSON error envelope, got %v", m)
	}
	errMsg, _ := m["error"].(string)
	if strings.TrimSpace(errMsg) == "" {
		t.Fatalf("expected non-empty error string in JSON error envelope, got %v", m)
	}
}

func assertSmokeNoLeak(t *testing.T, raw string, strip []string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec != "" && strings.Contains(raw, sec) {
			t.Fatal("output leaked raw secret")
		}
	}
	scrubbed := raw
	for _, s := range strip {
		if s != "" {
			scrubbed = strings.ReplaceAll(scrubbed, s, "<stripped>")
		}
	}
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		sum := sha256.Sum256([]byte(sec))
		digest := hex.EncodeToString(sum[:])
		if strings.Contains(scrubbed, digest) || strings.Contains(scrubbed, digest[:16]) {
			t.Fatal("output leaked secret digest")
		}
		if len(sec) >= 25 && strings.Contains(scrubbed, strconv.Itoa(len(sec))) {
			t.Fatalf("output leaked secret length %d", len(sec))
		}
	}
}

func runSmokeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestSmokeVersionAndProbeJSON(t *testing.T) {
	if !filepath.IsAbs(testBinary) {
		t.Fatalf("testBinary must be absolute, got %q", testBinary)
	}
	env, _, cloneRoot, matRoot, _ := smokeEnv(t)

	code, out, errOut := runSmokeCLI(t, env, "", "version", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("version --json failed code=%d out=%q err=%q", code, out, errOut)
	}
	ver := decodeSmokeJSON(t, out)
	if ok, _ := ver["ok"].(bool); !ok || strings.TrimSpace(fmt.Sprint(ver["version"])) == "" {
		t.Fatalf("unexpected version --json payload: %v", ver)
	}

	code, out, errOut = runSmokeCLI(t, env, "", "probe", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("probe --json failed code=%d out=%q err=%q", code, out, errOut)
	}
	var p struct {
		OK                  bool   `json:"ok"`
		Prompts             int    `json:"prompts"`
		SandboxProfileBytes int    `json:"sandbox_profile_bytes"`
		DiffOK              bool   `json:"diff_ok"`
		GitOK               bool   `json:"git_ok"`
		CloneRoot           string `json:"clone_root"`
		MaterialRoot        string `json:"material_root"`
		SandboxOK           bool   `json:"sandbox_ok"`
		SandboxMode         string `json:"sandbox_mode"`
	}
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatalf("decode probe --json: %v (raw=%q)", err, out)
	}
	if !p.OK || p.Prompts != 6 || p.SandboxProfileBytes <= 0 || !p.DiffOK || !p.GitOK ||
		p.CloneRoot != cloneRoot || p.MaterialRoot != matRoot || !p.SandboxOK || strings.TrimSpace(p.SandboxMode) == "" {
		t.Fatalf("unexpected probe --json schema payload: %+v", p)
	}
	if entries, err := os.ReadDir(matRoot); err != nil || len(entries) != 0 {
		t.Fatalf("expected clean material_root after probe, err=%v entries=%v", err, entries)
	}
}

func TestSmokeSecretAndHealthJSON(t *testing.T) {
	env, _, _, _, _ := smokeEnv(t)

	// 1. Fail-closed refusal on non-tmpfs host disk without --vps-secrets.
	diskDir := t.TempDir()
	if !secret.IsTmpfs(diskDir) {
		diskRT := filepath.Join(diskDir, "rt")
		diskCfg := filepath.Join(diskDir, "config.yaml")
		if err := os.WriteFile(diskCfg, []byte(fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", diskRT)), 0o600); err != nil {
			t.Fatalf("write diskCfg: %v", err)
		}
		refusedSec := "smoke-refused-secret-value-len37xxxxx"
		code, out, errOut := runSmokeCLI(t, env, refusedSec+"\n", "secret", "set", "gh-pat", "--config", diskCfg, "--json")
		assertSmokeJSONError(t, code, out)
		assertSmokeNoLeak(t, out+errOut, nil, refusedSec)
		if _, err := os.Stat(filepath.Join(diskRT, "secrets")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("secret set wrote on non-tmpfs disk: err=%v", err)
		}

		code, out, errOut = runSmokeCLI(t, env, "gh-pat="+refusedSec+"\n", "secret", "import", "--format", "env", "--config", diskCfg, "--json")
		assertSmokeJSONError(t, code, out)
		assertSmokeNoLeak(t, out+errOut, nil, refusedSec)
		if _, err := os.Stat(filepath.Join(diskRT, "secrets")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("secret import wrote on non-tmpfs disk: err=%v", err)
		}
	}

	// 2. Tmpfs persistence via /dev/shm when writable.
	if runtime.GOOS == "linux" && secret.IsTmpfs("/dev/shm") {
		shmBase, err := os.MkdirTemp("/dev/shm", "ar-smoke-shm-*")
		if err != nil {
			t.Fatalf("MkdirTemp /dev/shm: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(shmBase) })

		shmRT := filepath.Join(shmBase, "rt")
		shmCfg := filepath.Join(t.TempDir(), "shm-config.yaml")
		if err := os.WriteFile(shmCfg, []byte(fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", shmRT)), 0o600); err != nil {
			t.Fatalf("write shmCfg: %v", err)
		}
		setVal := "smoke-shm-set-secret-value-len37xxxx"
		impVal := "smoke-shm-imp-secret-value-len37xxxx"
		code, out, errOut := runSmokeCLI(t, env, setVal+"\r\n", "secret", "set", "gh-pat", "--config", shmCfg, "--json")
		if code != 0 {
			t.Fatalf("tmpfs secret set failed code=%d out=%q err=%q", code, out, errOut)
		}
		assertSmokeNoLeak(t, out+errOut, nil, setVal)
		raw, rErr := os.ReadFile(filepath.Join(shmRT, "secrets", "gh-pat"))
		info, sErr := os.Lstat(filepath.Join(shmRT, "secrets", "gh-pat"))
		if rErr != nil || string(raw) != setVal || sErr != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("unexpected tmpfs secret file: val=%q rErr=%v info=%v sErr=%v", string(raw), rErr, info, sErr)
		}

		code, out, errOut = runSmokeCLI(t, env, "lin-key="+impVal+"\n", "secret", "import", "--format", "env", "--config", shmCfg, "--json")
		if code != 0 {
			t.Fatalf("tmpfs secret import failed code=%d out=%q err=%q", code, out, errOut)
		}
		assertSmokeNoLeak(t, out+errOut, nil, impVal)
		if got, err := os.ReadFile(filepath.Join(shmRT, "secrets", "lin-key")); err != nil || string(got) != impVal {
			t.Fatalf("unexpected imported tmpfs secret: val=%q err=%v", string(got), err)
		}
	}

	// 3. Daemon control.sock secret persistence in RAM without host disk writes.
	sockBase, err := os.MkdirTemp("/tmp", "ar-smk-d-*")
	if err != nil {
		t.Fatalf("MkdirTemp /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockBase) })
	sockRT := filepath.Join(sockBase, "rt")
	sockCfg := filepath.Join(sockBase, "config.yaml")
	if err := os.WriteFile(sockCfg, []byte(fmt.Sprintf("version: 2\ninterval: \"1h\"\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", sockRT)), 0o600); err != nil {
		t.Fatalf("write sockCfg: %v", err)
	}
	dCmd := exec.Command(testBinary, "daemon", "--config", sockCfg, "--runtime-dir", sockRT, "--interval", "1h", "--json")
	dCmd.Env = mergeEnv(env, "AUTO_REVIEW_RUNTIME_DIR="+sockRT)
	dOutPipe, err := dCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var dErrBuf bytes.Buffer
	dCmd.Stderr = &dErrBuf
	if err := dCmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	readyCh := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(dOutPipe)
		closed := false
		for sc.Scan() {
			if !closed && strings.Contains(sc.Text(), `"daemon.ready"`) {
				close(readyCh)
				closed = true
			}
		}
	}()
	waitCh := make(chan error, 1)
	go func() { waitCh <- dCmd.Wait() }()
	t.Cleanup(func() {
		if dCmd.Process != nil {
			_ = dCmd.Process.Kill()
		}
	})
	select {
	case <-readyCh:
	case err := <-waitCh:
		t.Fatalf("daemon exited before ready: %v (stderr=%q)", err, dErrBuf.String())
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for daemon.ready (stderr=%q)", dErrBuf.String())
	}

	sockEnv := mergeEnv(env, "AUTO_REVIEW_RUNTIME_DIR="+sockRT)
	sockPat := "gh" + "p_" + strings.Repeat("SockSet7X", 4)
	sockImp := "lin_" + "api_" + strings.Repeat("SockImp8Y", 3)
	code, out, errOut := runSmokeCLI(t, sockEnv, sockPat+"\n", "secret", "set", "gh-pat", "--config", sockCfg, "--json")
	if code != 0 || decodeSmokeJSON(t, out)["ok"] != true {
		t.Fatalf("daemon secret set failed code=%d out=%q err=%q", code, out, errOut)
	}
	assertSmokeNoLeak(t, out+errOut, nil, sockPat)
	code, out, errOut = runSmokeCLI(t, sockEnv, "lin-key="+sockImp+"\n", "secret", "import", "--format", "env", "--config", sockCfg, "--json")
	if code != 0 || decodeSmokeJSON(t, out)["ok"] != true {
		t.Fatalf("daemon secret import failed code=%d out=%q err=%q", code, out, errOut)
	}
	assertSmokeNoLeak(t, out+errOut, nil, sockImp)
	if !secret.IsTmpfs(sockRT) {
		if _, err := os.Lstat(filepath.Join(sockRT, "secrets")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("daemon control.sock wrote secret to non-tmpfs disk: %v", err)
		}
	}
	_ = dCmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-waitCh:
		if err != nil {
			t.Fatalf("daemon SIGTERM exit: %v (stderr=%q)", err, dErrBuf.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon exit")
	}

	// 4. Independent --vps-secrets overlay + health --json upstream auth error vs config/runtime_dir/RPC failures.
	vpsPat := "gh" + "p_" + strings.Repeat("HealthPat9", 4)
	vpsLin := "lin_" + "api_" + strings.Repeat("HealthLin8", 3)
	overlaySec := "smoke-vps-overlay-secret-len37xxxxxx"
	var failUpstream atomic.Bool

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failUpstream.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad token " + vpsPat})
			return
		}
		if r.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer ghSrv.Close()

	linSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failUpstream.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad linear key " + vpsLin})
			return
		}
		_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"usr-1"}}}`))
	}))
	defer linSrv.Close()

	vpsDir := t.TempDir()
	vpsRT := filepath.Join(vpsDir, "rt")
	vpsCfg := filepath.Join(vpsDir, "config.yaml")
	cfgYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      gh-pat: SMOKE_VPS_GH_PAT
      lin-key: SMOKE_VPS_LIN_KEY
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
    base_url: %q
  lin:
    kind: linear
    token_secret: lin-key
    endpoint: %q
defaults:
  forge: github
  forge_auth: pat
  tracker: linear
  tracker_auth: lin
repos:
  - repo: acme/api
`, vpsRT, ghSrv.URL, linSrv.URL)
	if err := os.WriteFile(vpsCfg, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write vpsCfg: %v", err)
	}
	vpsEnv := mergeEnv(env, "AUTO_REVIEW_RUNTIME_DIR="+vpsRT, "SMOKE_VPS_GH_PAT="+vpsPat, "SMOKE_VPS_LIN_KEY="+vpsLin)

	// Ram mode ignores secrets.vps env mappings.
	code, out, errOut = runSmokeCLI(t, vpsEnv, "", "health", "--config", vpsCfg, "--json")
	if code != 0 || !strings.Contains(out, `"missing"`) {
		t.Fatalf("health ram mode unexpected: code=%d out=%q err=%q", code, out, errOut)
	}
	assertSmokeNoLeak(t, out+errOut, []string{vpsDir}, vpsPat, vpsLin)

	// --vps-secrets secret set overlay warns on stderr without mutating env or leaking.
	code, out, errOut = runSmokeCLI(t, vpsEnv, overlaySec+"\n", "secret", "set", "gh-pat", "--vps-secrets", "--config", vpsCfg, "--json")
	if code != 0 || decodeSmokeJSON(t, out)["ok"] != true || strings.TrimSpace(errOut) == "" {
		t.Fatalf("secret set --vps-secrets failed: code=%d out=%q err=%q", code, out, errOut)
	}
	assertSmokeNoLeak(t, out+errOut, []string{vpsDir}, overlaySec)

	// health --vps-secrets --json reports healthy adapters on 200.
	code, out, errOut = runSmokeCLI(t, vpsEnv, "", "health", "--vps-secrets", "--config", vpsCfg, "--json")
	if code != 0 {
		t.Fatalf("health --vps-secrets ok failed: code=%d out=%q err=%q", code, out, errOut)
	}
	var hp struct {
		OK       bool   `json:"ok"`
		Mode     string `json:"mode"`
		Forges   []struct {
			Profile string `json:"profile"`
			OK      bool   `json:"ok"`
			Login   string `json:"login"`
			Error   string `json:"error"`
		} `json:"forges"`
		Trackers []struct {
			Profile string `json:"profile"`
			OK      bool   `json:"ok"`
			Error   string `json:"error"`
		} `json:"trackers"`
	}
	if err := json.Unmarshal([]byte(out), &hp); err != nil {
		t.Fatalf("decode health ok JSON: %v (out=%q)", err, out)
	}
	if !hp.OK || hp.Mode != "vps" || len(hp.Forges) != 1 || !hp.Forges[0].OK || hp.Forges[0].Login != "alice" || len(hp.Trackers) != 1 || !hp.Trackers[0].OK {
		t.Fatalf("unexpected healthy health payload: %+v", hp)
	}
	assertSmokeNoLeak(t, out+errOut, []string{vpsDir}, vpsPat, vpsLin)

	// health --vps-secrets --json on upstream 401 exits 0 with per-adapter ok=false and scrubbed error.
	failUpstream.Store(true)
	code, out, errOut = runSmokeCLI(t, vpsEnv, "", "health", "--vps-secrets", "--config", vpsCfg, "--json")
	if code != 0 {
		t.Fatalf("health --json on upstream 401 exited %d, want 0 (out=%q err=%q)", code, out, errOut)
	}
	hp = struct {
		OK       bool   `json:"ok"`
		Mode     string `json:"mode"`
		Forges   []struct {
			Profile string `json:"profile"`
			OK      bool   `json:"ok"`
			Login   string `json:"login"`
			Error   string `json:"error"`
		} `json:"forges"`
		Trackers []struct {
			Profile string `json:"profile"`
			OK      bool   `json:"ok"`
			Error   string `json:"error"`
		} `json:"trackers"`
	}{}
	if err := json.Unmarshal([]byte(out), &hp); err != nil {
		t.Fatalf("decode failing health JSON: %v (out=%q)", err, out)
	}
	if !hp.OK || len(hp.Forges) != 1 || hp.Forges[0].OK || strings.TrimSpace(hp.Forges[0].Error) == "" ||
		len(hp.Trackers) != 1 || hp.Trackers[0].OK || strings.TrimSpace(hp.Trackers[0].Error) == "" {
		t.Fatalf("expected ok=false + scrubbed error on upstream 401: %+v", hp)
	}
	assertSmokeNoLeak(t, out+errOut, []string{vpsDir}, vpsPat, vpsLin)

	// Invalid config and symlink runtime_dir exit non-zero.
	code, out, _ = runSmokeCLI(t, vpsEnv, "", "health", "--config", filepath.Join(vpsDir, "missing.yaml"), "--json")
	assertSmokeJSONError(t, code, out)

	symReal := filepath.Join(vpsDir, "real-rt")
	if err := os.MkdirAll(symReal, 0o700); err != nil {
		t.Fatalf("mkdir symReal: %v", err)
	}
	symRT := filepath.Join(vpsDir, "sym-rt")
	if err := os.Symlink(symReal, symRT); err != nil {
		t.Fatalf("symlink symRT: %v", err)
	}
	symCfg := filepath.Join(vpsDir, "sym.yaml")
	if err := os.WriteFile(symCfg, []byte(fmt.Sprintf("version: 2\nsecrets:\n  runtime_dir: %q\n", symRT)), 0o600); err != nil {
		t.Fatalf("write symCfg: %v", err)
	}
	code, out, _ = runSmokeCLI(t, vpsEnv, "", "health", "--config", symCfg, "--json")
	assertSmokeJSONError(t, code, out)

	// Daemon RPC failure exits non-zero with JSON error envelope.
	rpcBase, err := os.MkdirTemp("/tmp", "ar-smk-rpc-*")
	if err != nil {
		t.Fatalf("MkdirTemp /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rpcBase) })
	rpcRT := filepath.Join(rpcBase, "rt")
	if err := os.MkdirAll(rpcRT, 0o700); err != nil {
		t.Fatalf("mkdir rpcRT: %v", err)
	}
	ln, err := net.Listen("unix", filepath.Join(rpcRT, "control.sock"))
	if err != nil {
		t.Fatalf("listen control.sock: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_ = os.Chmod(filepath.Join(rpcRT, "control.sock"), 0o600)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				var req struct {
					ID int64 `json:"id"`
				}
				if json.NewDecoder(conn).Decode(&req) == nil {
					_ = json.NewEncoder(conn).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"error":   map[string]any{"code": -32000, "message": "rpc health failure " + vpsPat},
					})
				}
			}(c)
		}
	}()
	rpcCfg := filepath.Join(rpcBase, "config.yaml")
	if err := os.WriteFile(rpcCfg, []byte(fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", rpcRT)), 0o600); err != nil {
		t.Fatalf("write rpcCfg: %v", err)
	}
	code, out, errOut = runSmokeCLI(t, mergeEnv(env, "AUTO_REVIEW_RUNTIME_DIR="+rpcRT), "", "health", "--config", rpcCfg, "--json")
	assertSmokeJSONError(t, code, out)
	assertSmokeNoLeak(t, out+errOut, []string{rpcBase}, vpsPat)
}

func TestSmokeRepoAndCheckExitCodesJSON(t *testing.T) {
	env, _, _, _, _ := smokeEnv(t)
	const (
		headSHA = "2222222222222222222222222222222222222222"
		oldSHA  = "1111111111111111111111111111111111111111"
	)
	tok := "gh" + "p_" + strings.Repeat("SmokeChk7Z", 4)
	cleanBody, _ := prompt.FormatReviewWithMark("ok", headSHA, model.Verdict{Kind: model.VerdictClean}, 1700000001)
	findingsBody, _ := prompt.FormatReviewWithMark("bad", headSHA, model.Verdict{Kind: model.VerdictFindings, Findings: 3}, 1700000002)
	staleBody, _ := prompt.FormatReviewWithMark("old", oldSHA, model.Verdict{Kind: model.VerdictClean}, 1700000000)

	var mode atomic.Value
	mode.Store("clean")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		cur, _ := mode.Load().(string)
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
		case "/repos/acme/api/pulls/7":
			if cur == "error" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprintf(w, `{"message":"boom %s"}`, tok)
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{"number":7,"title":"Smoke PR","body":"","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev","type":"User"},"head":{"sha":%q,"ref":"feat/smoke"},"base":{"ref":"v2"},"labels":[],"assignees":[]}`, headSHA)))
		case "/repos/acme/api/pulls/7/reviews":
			switch cur {
			case "clean":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":1,"user":{"login":"alice"},"commit_id":%q,"state":"APPROVED","body":%q}]`, headSHA, cleanBody)))
			case "stale":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":2,"user":{"login":"alice"},"commit_id":%q,"state":"APPROVED","body":%q}]`, oldSHA, staleBody)))
			case "findings":
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"id":3,"user":{"login":"alice"},"commit_id":%q,"state":"REQUEST_CHANGES","body":%q}]`, headSHA, findingsBody)))
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      gh-pat: SMOKE_CHECK_PAT
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
    base_url: %q
defaults:
  forge: github
  forge_auth: pat
`, filepath.Join(dir, "rt"), srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	chkEnv := mergeEnv(env, "SMOKE_CHECK_PAT="+tok)

	// repo add / pause / list / resume --json
	for _, args := range [][]string{
		{"repo", "add", "acme/api", "--no-verify", "--config", cfgPath, "--json"},
		{"repo", "pause", "acme/api", "--reason", "release freeze", "--config", cfgPath, "--json"},
	} {
		code, out, errOut := runSmokeCLI(t, chkEnv, "", args...)
		if code != 0 || decodeSmokeJSON(t, out)["ok"] != true {
			t.Fatalf("%v failed: code=%d out=%q err=%q", args, code, out, errOut)
		}
	}
	code, out, errOut := runSmokeCLI(t, chkEnv, "", "repo", "list", "--config", cfgPath, "--json")
	if code != 0 {
		t.Fatalf("repo list failed: code=%d out=%q err=%q", code, out, errOut)
	}
	var lp struct {
		OK    bool `json:"ok"`
		Repos []struct {
			Repo         string `json:"repo"`
			Paused       bool   `json:"paused"`
			PausedReason string `json:"paused_reason"`
		} `json:"repos"`
	}
	if err := json.Unmarshal([]byte(out), &lp); err != nil || !lp.OK || len(lp.Repos) != 1 ||
		lp.Repos[0].Repo != "acme/api" || !lp.Repos[0].Paused || lp.Repos[0].PausedReason != "release freeze" {
		t.Fatalf("unexpected repo list --json: err=%v payload=%+v", err, lp)
	}
	code, out, errOut = runSmokeCLI(t, chkEnv, "", "repo", "resume", "acme/api", "--config", cfgPath, "--json")
	if code != 0 || decodeSmokeJSON(t, out)["ok"] != true {
		t.Fatalf("repo resume failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// check exit codes 0, 2, 3, 1
	for _, tc := range []struct {
		mode     string
		wantExit int
		reviewed bool
		stale    bool
		findings int
	}{
		{"clean", 0, true, false, 0},
		{"unreviewed", 2, false, false, 0},
		{"stale", 2, false, true, 0},
		{"findings", 3, true, false, 3},
	} {
		mode.Store(tc.mode)
		code, out, errOut := runSmokeCLI(t, chkEnv, "", "check", "acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json")
		if code != tc.wantExit {
			t.Fatalf("check %s exit=%d, want %d (out=%q err=%q)", tc.mode, code, tc.wantExit, out, errOut)
		}
		var cp struct {
			OK       bool `json:"ok"`
			Reviewed bool `json:"reviewed"`
			Stale    bool `json:"stale"`
			Findings int  `json:"findings"`
		}
		if err := json.Unmarshal([]byte(out), &cp); err != nil || !cp.OK || cp.Reviewed != tc.reviewed || cp.Stale != tc.stale || cp.Findings != tc.findings {
			t.Fatalf("check %s payload=%+v err=%v", tc.mode, cp, err)
		}
		assertSmokeNoLeak(t, out+errOut, []string{headSHA, oldSHA, dir}, tok)
	}

	mode.Store("error")
	code, out, errOut = runSmokeCLI(t, chkEnv, "", "check", "acme/api", "7", "--vps-secrets", "--config", cfgPath, "--json")
	if code != 1 {
		t.Fatalf("check error exit=%d, want 1 (out=%q err=%q)", code, out, errOut)
	}
	assertSmokeJSONError(t, code, out)
	assertSmokeNoLeak(t, out+errOut, []string{headSHA, oldSHA, dir}, tok)
}

func TestSmokeTickStatusAndDaemonJSON(t *testing.T) {
	env, rtDir, cloneRoot, matRoot, binDir := smokeEnv(t)

	// Setup bare repo + PR #7 + local clone.
	seed := filepath.Join(t.TempDir(), "seed")
	runSmokeGit(t, "", "init", "-b", "v2", seed)
	runSmokeGit(t, seed, "config", "user.name", "Test Bot")
	runSmokeGit(t, seed, "config", "user.email", "bot@example.com")
	if err := os.WriteFile(filepath.Join(seed, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatalf("write seed: %v", err)
	}
	runSmokeGit(t, seed, "add", ".")
	runSmokeGit(t, seed, "commit", "-m", "base")

	bare := filepath.Join(t.TempDir(), "origin.git")
	runSmokeGit(t, "", "clone", "--bare", seed, bare)

	prDir := filepath.Join(t.TempDir(), "pr")
	runSmokeGit(t, "", "clone", bare, prDir)
	runSmokeGit(t, prDir, "config", "user.name", "Author")
	runSmokeGit(t, prDir, "config", "user.email", "author@example.org")
	if err := os.WriteFile(filepath.Join(prDir, "app.go"), []byte("package app\n\nfunc Smoke() bool { return true }\n"), 0o644); err != nil {
		t.Fatalf("write pr app.go: %v", err)
	}
	runSmokeGit(t, prDir, "add", ".")
	runSmokeGit(t, prDir, "commit", "-m", "smoke pr change")
	headSHA := runSmokeGit(t, prDir, "rev-parse", "HEAD")
	runSmokeGit(t, prDir, "push", "origin", "HEAD:refs/pull/7/head")

	repoDir := filepath.Join(cloneRoot, "acme", "api")
	runSmokeGit(t, "", "clone", bare, repoDir)

	// GitHub App key and local Forge/Issues server.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE " + "KEY", Bytes: der}))
	pemPath := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(pemPath, []byte(pemText), 0o600); err != nil {
		t.Fatalf("write pem: %v", err)
	}

	instTok := "inst-tok-" + strings.Repeat("SmokeApp7", 3)
	oauthTok := "claude-smoke-oauth-" + strings.Repeat("Z7", 7)
	tickEnv := mergeEnv(env, "SMOKE_CLAUDE_OAUTH="+oauthTok)

	var mu sync.Mutex
	var postedReviews int
	var postedChecks int
	var reviewed atomic.Bool

	verifyJWT := func(authHdr string) {
		if !strings.HasPrefix(authHdr, "Bearer ") {
			t.Fatalf("expected Bearer JWT, got %q", authHdr)
		}
		parts := strings.Split(strings.TrimPrefix(authHdr, "Bearer "), ".")
		if len(parts) != 3 {
			t.Fatalf("invalid JWT parts: %d", len(parts))
		}
		sig, sErr := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if sErr != nil || rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
			t.Fatalf("JWT verify failed: %v", sErr)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			verifyJWT(r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"id":42,"slug":"smoke-app"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
			verifyJWT(r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      instTok,
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		default:
			if r.Header.Get("Authorization") != "Bearer "+instTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls":
				w.Header().Set("ETag", `"smoke-etag-1"`)
				w.Header().Set("X-RateLimit-Limit", "5000")
				w.Header().Set("X-RateLimit-Remaining", "4990")
				w.Header().Set("X-RateLimit-Reset", "1700001234")
				_, _ = w.Write([]byte(fmt.Sprintf(`[{"number":7,"title":"Smoke PR","body":"Closes #14","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev","type":"User"},"head":{"sha":%q,"ref":"feat/smoke"},"base":{"ref":"v2"},"labels":[],"assignees":[]}]`, headSHA)))
			case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls/7":
				_, _ = w.Write([]byte(fmt.Sprintf(`{"number":7,"title":"Smoke PR","body":"Closes #14","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev","type":"User"},"head":{"sha":%q,"ref":"feat/smoke"},"base":{"ref":"v2"},"labels":[],"assignees":[]}`, headSHA)))
			case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls/7/reviews":
				if reviewed.Load() {
					body, _ := prompt.FormatReviewWithMark("ok", headSHA, model.Verdict{Kind: model.VerdictClean}, 1700000000)
					_ = json.NewEncoder(w).Encode([]map[string]any{{
						"id": 201, "user": map[string]string{"login": "smoke-app[bot]"},
						"commit_id": headSHA, "state": "APPROVED", "body": body,
						"submitted_at": "2026-03-01T12:05:00Z",
					}})
					return
				}
				_, _ = w.Write([]byte(`[]`))
			case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/pulls/7/reviews":
				reviewed.Store(true)
				mu.Lock()
				postedReviews++
				mu.Unlock()
				_, _ = w.Write([]byte(`{"id":201,"state":"SUBMITTED"}`))
			case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/check-runs":
				mu.Lock()
				postedChecks++
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":301,"status":"completed"}`))
			case r.URL.Path == "/repos/acme/api/pulls/7/comments", r.URL.Path == "/repos/acme/api/issues/7/comments":
				_, _ = w.Write([]byte(`[]`))
			case r.URL.Path == "/repos/acme/api/actions/runs":
				_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
			case r.URL.Path == "/repos/acme/api/commits/"+headSHA+"/check-runs":
				_, _ = w.Write([]byte(`{"check_runs":[]}`))
			case r.URL.Path == "/repos/acme/api/commits/"+headSHA+"/status":
				_, _ = w.Write([]byte(`{"state":"success","statuses":[]}`))
			case r.URL.Path == "/graphql":
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), "closingIssuesReferences") {
					_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[]}}}}}`))
					return
				}
				_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"smoke-app[bot]"}}}`))
			case r.URL.Path == "/repos/acme/api/issues/14":
				_, _ = w.Write([]byte(`{"number":14,"title":"v2 test suite","body":"Smoke issue.","state":"open","html_url":"https://github.com/acme/api/issues/14"}`))
			default:
				http.NotFound(w, r)
			}
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgYAML := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      claude-oauth: SMOKE_CLAUDE_OAUTH
    files:
      app-key: %q
auth:
  app:
    kind: github-app
    app_id: 42
    installation_id: 84
    private_key_secret: app-key
    base_url: %q
  claude:
    kind: claude-code
    token_secret: claude-oauth
defaults:
  forge: github
  forge_auth: app
  tracker: github-issues
  harness: claude-code
  harness_auth: claude
  model: sonnet
  small_model: haiku
  small_under: 500
  timeout: 600s
  publish_check_run: true
  check_run_name: auto-review
repos:
  - repo: acme/api
`, rtDir, pemPath, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Poison shims verify --dry-run never spawns claude or agy.
	poisonMarker := filepath.Join(t.TempDir(), "harness-ran")
	for _, tool := range []string{"claude", "agy"} {
		p := filepath.Join(binDir, tool)
		if err := os.WriteFile(p, []byte(fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 99\n", poisonMarker)), 0o755); err != nil {
			t.Fatalf("write poison %s: %v", tool, err)
		}
	}
	code, out, errOut := runSmokeCLI(t, tickEnv, "", "tick", "acme/api", "--pr", "7", "--dry-run", "--vps-secrets", "--config", cfgPath, "--json")
	if code != 0 {
		t.Fatalf("tick --dry-run failed: code=%d out=%q err=%q", code, out, errOut)
	}
	var dryPayload struct {
		OK       bool   `json:"ok"`
		Repo     string `json:"repo"`
		PR       int    `json:"pr"`
		DryRun   bool   `json:"dry_run"`
		HeadSHA  string `json:"head_sha"`
		Model    string `json:"model"`
		Lines    int    `json:"lines"`
		Files    int    `json:"files"`
		TimeoutS int    `json:"timeout_s"`
	}
	if err := json.Unmarshal([]byte(out), &dryPayload); err != nil || !dryPayload.OK ||
		dryPayload.Repo != "acme/api" || dryPayload.PR != 7 || !dryPayload.DryRun ||
		dryPayload.HeadSHA != headSHA || dryPayload.Model != "haiku" ||
		dryPayload.Lines <= 0 || dryPayload.Files <= 0 || dryPayload.TimeoutS != 600 {
		t.Fatalf("unexpected dry-run payload: err=%v payload=%+v", err, dryPayload)
	}
	if _, err := os.Stat(poisonMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("--dry-run executed harness binary")
	}
	assertSmokeNoLeak(t, out+errOut, []string{headSHA, rtDir, cloneRoot, matRoot, binDir}, pemText, instTok, oauthTok)

	// Install mock claude and agy shims for live tick.
	cleanEnvelope := `{"type":"result","subtype":"success","is_error":false,"result":"AUTO-REVIEW-BEGIN\n**No findings.**\n","total_cost_usd":0.01,"usage":{"output_tokens":12}}`
	for _, tool := range []string{"claude", "agy"} {
		p := filepath.Join(binDir, tool)
		script := fmt.Sprintf("#!/bin/sh\nset -eu\ntest ! -d .git\ntest -f .auto-review-pr.md\ntest -f .auto-review-diff.patch\ncat <<'__SMOKE_EOF__'\n%s\n__SMOKE_EOF__\n", cleanEnvelope)
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatalf("write mock %s: %v", tool, err)
		}
		_ = os.Chmod(p, 0o755)
	}

	// Live tick --pr 7 --json.
	code, out, errOut = runSmokeCLI(t, tickEnv, "", "tick", "acme/api", "--pr", "7", "--config", cfgPath, "--vps-secrets", "--json")
	if code != 0 {
		t.Fatalf("live tick failed: code=%d out=%q err=%q", code, out, errOut)
	}
	var livePayload struct {
		OK             bool   `json:"ok"`
		Repo           string `json:"repo"`
		PR             int    `json:"pr"`
		DryRun         bool   `json:"dry_run"`
		HeadSHA        string `json:"head_sha"`
		Model          string `json:"model"`
		Verdict        string `json:"verdict"`
		Findings       int    `json:"findings"`
		EventPosted    string `json:"event_posted"`
		CheckRunPosted bool   `json:"check_run_posted"`
	}
	if err := json.Unmarshal([]byte(out), &livePayload); err != nil || !livePayload.OK ||
		livePayload.Repo != "acme/api" || livePayload.PR != 7 || livePayload.DryRun ||
		livePayload.HeadSHA != headSHA || livePayload.Model != "haiku" || livePayload.Verdict != "clean" ||
		livePayload.Findings != 0 || livePayload.EventPosted != "APPROVE" || !livePayload.CheckRunPosted {
		t.Fatalf("unexpected live tick payload: err=%v payload=%+v", err, livePayload)
	}
	assertSmokeNoLeak(t, out+errOut, []string{headSHA, rtDir, cloneRoot, matRoot, binDir}, pemText, instTok, oauthTok)

	// Reset reviewed flag and run standalone tick + status --json.
	reviewed.Store(false)
	code, out, errOut = runSmokeCLI(t, tickEnv, "", "tick", "--config", cfgPath, "--vps-secrets", "--json")
	if code != 0 {
		t.Fatalf("standalone tick failed: code=%d out=%q err=%q", code, out, errOut)
	}
	stTick := decodeSmokeJSON(t, out)
	if ok, _ := stTick["ok"].(bool); !ok || stTick["phase"] != "idle" || stTick["reviewed"] != float64(1) || stTick["errors"] != float64(0) {
		t.Fatalf("unexpected standalone tick payload: %v", stTick)
	}
	mu.Lock()
	gotReviews, gotChecks := postedReviews, postedChecks
	mu.Unlock()
	if gotReviews != 2 || gotChecks != 2 {
		t.Fatalf("postedReviews=%d postedChecks=%d, want 2/2", gotReviews, gotChecks)
	}
	if entries, err := os.ReadDir(filepath.Join(repoDir, ".git", "worktrees")); err == nil && len(entries) != 0 {
		t.Fatalf("worktrees left behind: %v", entries)
	}
	if entries, err := os.ReadDir(matRoot); err == nil && len(entries) != 0 {
		t.Fatalf("material dirs left behind: %v", entries)
	}

	code, out, errOut = runSmokeCLI(t, tickEnv, "", "status", "--config", cfgPath, "--vps-secrets", "--json")
	if code != 0 {
		t.Fatalf("status --json failed: code=%d out=%q err=%q", code, out, errOut)
	}
	var stPayload struct {
		OK bool `json:"ok"`
		model.StatusSnapshot
	}
	if err := json.Unmarshal([]byte(out), &stPayload); err != nil || !stPayload.OK ||
		stPayload.Phase != "stopped" || stPayload.RateLimit == nil || stPayload.RateLimit.CoreRemaining != 4990 ||
		stPayload.RecentResults["acme/api#7"].Result != "clean" {
		t.Fatalf("unexpected status --json payload: err=%v payload=%+v", err, stPayload)
	}

	// daemon --help and error envelopes.
	code, out, errOut = runSmokeCLI(t, tickEnv, "", "daemon", "--help")
	if code != 0 {
		t.Fatalf("daemon --help failed: code=%d out=%q err=%q", code, out, errOut)
	}
	for _, tok := range []string{"daemon", "--config", "--runtime-dir", "--interval", "--vps-secrets", "--json"} {
		if !strings.Contains(out, tok) {
			t.Fatalf("daemon --help missing %q: %q", tok, out)
		}
	}
	for _, args := range [][]string{
		{"daemon", "--unknown-flag", "--json"},
		{"daemon", "--config", filepath.Join(t.TempDir(), "missing.yaml"), "--json"},
	} {
		code, out, _ = runSmokeCLI(t, tickEnv, "", args...)
		assertSmokeJSONError(t, code, out)
	}
}

func TestSmokeMCPStdioFraming(t *testing.T) {
	env, rtDir, _, _, _ := smokeEnv(t)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\nrepos:\n  - repo: acme/api\n", rtDir)), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// 1. NDJSON stdio session.
	ndjsonReq := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"smoke-ndjson"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"auto_review_status","arguments":{}}}`,
	}, "\n") + "\n"
	code, out, errOut := runSmokeCLI(t, env, ndjsonReq, "mcp", "--config", cfgPath, "--runtime-dir", rtDir)
	if code != 0 {
		t.Fatalf("mcp NDJSON failed code=%d out=%q err=%q", code, out, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 NDJSON responses, got %d: %q", len(lines), out)
	}
	if !strings.Contains(lines[0], "protocolVersion") || !strings.Contains(lines[1], "auto_review_status") {
		t.Fatalf("unexpected NDJSON init/tools responses: %v", lines[:2])
	}
	var stResp struct {
		Result struct {
			StructuredContent struct {
				OK    bool   `json:"ok"`
				Phase string `json:"phase"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &stResp); err != nil || !stResp.Result.StructuredContent.OK || stResp.Result.StructuredContent.Phase != "stopped" {
		t.Fatalf("unexpected NDJSON auto_review_status response: err=%v raw=%q", err, lines[2])
	}

	// 2. Content-Length LSP framing.
	frame := func(s string) string { return fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(s), s) }
	lspReq := frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"smoke-lsp"}}}`) +
		frame(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`) +
		frame(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"auto_review_status","arguments":{}}}`)
	code, out, errOut = runSmokeCLI(t, env, lspReq, "mcp", "--config", cfgPath, "--runtime-dir", rtDir)
	if code != 0 {
		t.Fatalf("mcp LSP failed code=%d out=%q err=%q", code, out, errOut)
	}
	br := bufio.NewReader(strings.NewReader(out))
	for wantID := 1; wantID <= 3; wantID++ {
		cl := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read LSP header #%d: %v", wantID, err)
			}
			tLine := strings.TrimRight(line, "\r\n")
			if tLine == "" {
				break
			}
			if k, v, ok := strings.Cut(tLine, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
				cl, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		if cl <= 0 {
			t.Fatalf("invalid Content-Length %d on frame #%d", cl, wantID)
		}
		body := make([]byte, cl)
		if _, err := io.ReadFull(br, body); err != nil {
			t.Fatalf("read LSP body #%d: %v", wantID, err)
		}
		resp := decodeSmokeJSON(t, string(body))
		if int(resp["id"].(float64)) != wantID {
			t.Fatalf("LSP frame #%d got id=%v", wantID, resp["id"])
		}
	}

	// 3. --json refusal keeps stdout clean.
	for _, args := range [][]string{{"mcp", "--json"}, {"mcp", "--json=true"}} {
		code, out, errOut = runSmokeCLI(t, env, "", args...)
		if code == 0 || strings.TrimSpace(out) != "" || strings.TrimSpace(errOut) == "" {
			t.Fatalf("%v expected non-zero + clean stdout + stderr error, got code=%d out=%q err=%q", args, code, out, errOut)
		}
	}
}
