package cli_test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/cli"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func assertOutputNoSecretLeak(t *testing.T, output string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(output, sec) {
			t.Fatalf("output leaked raw secret")
		}
		sum := sha256.Sum256([]byte(sec))
		digest := hex.EncodeToString(sum[:])
		if strings.Contains(output, digest) || strings.Contains(output, digest[:16]) {
			t.Fatalf("output leaked secret digest")
		}
		if len(sec) >= 25 {
			if strings.Contains(output, strconv.Itoa(len(sec))) {
				t.Fatalf("output leaked secret length %d: %q", len(sec), output)
			}
		}
	}
}

func writeTestRSAPEMFile(t *testing.T, path string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRI" + "VATE KEY", Bytes: der}))
	if err := os.WriteFile(path, []byte(pemText), 0o600); err != nil {
		t.Fatalf("write pem file: %v", err)
	}
	return pemText
}

func TestSecretSetAndImportRefuseNonTmpfsHostDisk(t *testing.T) {
	dir := t.TempDir()
	rtDir := filepath.Join(dir, "host-runtime")
	if secret.IsTmpfs(dir) {
		return
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgBody := fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", rtDir)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	secVal := "host-disk-refusal-secret-value-len37xx"
	var stdout, stderr bytes.Buffer
	code := cli.RunSecret(
		[]string{"set", "gh-pat", "--config", cfgPath, "--json"},
		strings.NewReader(secVal+"\n"),
		&stdout,
		&stderr,
	)
	assertJSONErrorEnvelope(t, code, stdout.String())
	assertOutputNoSecretLeak(t, stdout.String()+stderr.String(), secVal)
	if _, err := os.Stat(filepath.Join(rtDir, "secrets")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secret set wrote to non-tmpfs host disk: stat err=%v", err)
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.RunSecret(
		[]string{"import", "--format", "env", "--config", cfgPath, "--json"},
		strings.NewReader("gh-pat="+secVal+"\n"),
		&stdout,
		&stderr,
	)
	assertJSONErrorEnvelope(t, code, stdout.String())
	assertOutputNoSecretLeak(t, stdout.String()+stderr.String(), secVal)
	if _, err := os.Stat(filepath.Join(rtDir, "secrets")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secret import wrote to non-tmpfs host disk: stat err=%v", err)
	}
}

func TestSecretSetAndImportOnTmpfs(t *testing.T) {
	if runtime.GOOS != "linux" || !secret.IsTmpfs("/dev/shm") {
		return
	}

	shmDir, err := os.MkdirTemp("/dev/shm", "auto-review-cli-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shmDir) })

	rtDir := filepath.Join(shmDir, "rt")
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	cfgBody := fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", rtDir)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Single secret set with CRLF and preserved internal spacing.
	secSetVal := "  alpha  line1\n  beta  line2-len37xx"
	var stdout, stderr bytes.Buffer
	code := cli.RunSecret(
		[]string{"set", "gh-pat", "--config", cfgPath, "--json"},
		strings.NewReader("  alpha  line1\r\n  beta  line2-len37xx\r\n"),
		&stdout,
		&stderr,
	)
	if code != 0 {
		t.Fatalf("secret set failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	res := decodeJSONObject(t, stdout.String())
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("secret set expected ok=true, got %v", res)
	}
	assertOutputNoSecretLeak(t, stdout.String()+stderr.String(), secSetVal)

	raw, err := os.ReadFile(filepath.Join(rtDir, "secrets", "gh-pat"))
	if err != nil || string(raw) != secSetVal {
		t.Fatalf("tmpfs secret file content = %q (err=%v), want %q", string(raw), err, secSetVal)
	}
	info, err := os.Lstat(filepath.Join(rtDir, "secrets", "gh-pat"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("tmpfs secret file perms = %v (err=%v), want 0600", info, err)
	}

	// Import formats: env, json, and auto.
	envSecret := "imported-env-secret-value-exact-len37"
	jsonSecret := "line1-json-secret\nline2-json-secret-37"
	autoSecret := "imported-auto-secret-value-exact-len37"

	importCases := []struct {
		name   string
		format string
		body   string
		check  map[string]string
	}{
		{
			name:   "env",
			format: "env",
			body:   "env_key=" + envSecret + "\n",
			check:  map[string]string{"env_key": envSecret},
		},
		{
			name:   "json",
			format: "json",
			body:   `{"json_key":"line1-json-secret\nline2-json-secret-37"}`,
			check:  map[string]string{"json_key": jsonSecret},
		},
		{
			name:   "auto",
			format: "auto",
			body:   `{"auto_key":"` + autoSecret + `"}`,
			check:  map[string]string{"auto_key": autoSecret},
		},
	}

	for _, tc := range importCases {
		t.Run("import-"+tc.name, func(t *testing.T) {
			stdout.Reset()
			stderr.Reset()
			code := cli.RunSecret(
				[]string{"import", "--format", tc.format, "--config", cfgPath, "--json"},
				strings.NewReader(tc.body),
				&stdout,
				&stderr,
			)
			if code != 0 {
				t.Fatalf("secret import %s failed (code=%d stdout=%q stderr=%q)", tc.format, code, stdout.String(), stderr.String())
			}
			out := decodeJSONObject(t, stdout.String())
			if ok, _ := out["ok"].(bool); !ok {
				t.Fatalf("secret import %s expected ok=true, got %v", tc.format, out)
			}
			for k, wantVal := range tc.check {
				assertOutputNoSecretLeak(t, stdout.String()+stderr.String(), wantVal)
				got, err := os.ReadFile(filepath.Join(rtDir, "secrets", k))
				if err != nil || string(got) != wantVal {
					t.Fatalf("imported file %s = %q (err=%v), want %q", k, string(got), err, wantVal)
				}
			}
		})
	}

	// Oversized stdin (> 1 MiB) and invalid secret names fail with JSON error envelope.
	stdout.Reset()
	stderr.Reset()
	oversize := bytes.Repeat([]byte("a"), (1<<20)+1)
	code = cli.RunSecret([]string{"set", "gh-pat", "--config", cfgPath, "--json"}, bytes.NewReader(oversize), &stdout, &stderr)
	assertJSONErrorEnvelope(t, code, stdout.String())

	for _, badName := range []string{"../escape", "-leading", ".leading", "has..dots"} {
		stdout.Reset()
		stderr.Reset()
		code = cli.RunSecret([]string{"set", badName, "--config", cfgPath, "--json"}, strings.NewReader("valid-secret-123\n"), &stdout, &stderr)
		assertJSONErrorEnvelope(t, code, stdout.String())
	}
}

func TestSecretGetAndExportAbsent(t *testing.T) {
	for _, args := range [][]string{
		{"get", "gh-pat", "--json"},
		{"export", "--json"},
		{"get", "gh-pat"},
		{"export"},
	} {
		var stdout, stderr bytes.Buffer
		code := cli.RunSecret(args, strings.NewReader(""), &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit for %v", args)
		}
		if args[len(args)-1] == "--json" {
			assertJSONErrorEnvelope(t, code, stdout.String())
		}
	}

	var stdout, stderr bytes.Buffer
	code := cli.RunSecret([]string{"--help"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("secret --help failed: code=%d stderr=%q", code, stderr.String())
	}
	helpOut := strings.ToLower(stdout.String() + stderr.String())
	if strings.Contains(helpOut, "secret get") || strings.Contains(helpOut, "secret export") {
		t.Fatalf("secret --help must not advertise get or export: %s", helpOut)
	}
}

func TestSecretSetVPSOverlayAndWarning(t *testing.T) {
	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")
	envName := "AUTO_REVIEW_CLI_TEST_VPS_PAT"
	t.Setenv(envName, "original-vps-env-value")

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgBody := fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n  vps:\n    env:\n      gh-pat: %s\n", rtDir, envName)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	overlaySec := "vps-overlay-secret-value-exact-len37x"
	var stdout, stderr bytes.Buffer
	code := cli.RunSecret(
		[]string{"set", "gh-pat", "--vps-secrets", "--config", cfgPath, "--json"},
		strings.NewReader(overlaySec+"\n"),
		&stdout,
		&stderr,
	)
	if code != 0 {
		t.Fatalf("secret set --vps-secrets failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	res := decodeJSONObject(t, stdout.String())
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("expected ok=true, got %v", res)
	}
	if strings.TrimSpace(stderr.String()) == "" {
		t.Fatal("expected warning on stderr for VPSStore.Set overlay")
	}
	if os.Getenv(envName) != "original-vps-env-value" {
		t.Fatalf("host env var modified: %q", os.Getenv(envName))
	}
	assertOutputNoSecretLeak(t, stdout.String()+stderr.String(), overlaySec, "original-vps-env-value")
}

func TestHealthDefaultDisabledVPSAndOverride(t *testing.T) {
	dir := t.TempDir()
	rtDir := filepath.Join(dir, "rt")
	pemPath := filepath.Join(dir, "app.pem")
	pemText := writeTestRSAPEMFile(t, pemPath)

	envName := "AUTO_REVIEW_HEALTH_TEST_PAT"
	envSecret := "health-vps-env-secret-value-exact-37x"
	t.Setenv(envName, envSecret)

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgBody := fmt.Sprintf(`version: 2
secrets:
  mode: ram
  runtime_dir: %q
  vps:
    env:
      gh-pat: %s
    files:
      app-key: %q
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
  app:
    kind: github-app
    app_id: 10
    installation_id: 20
    private_key_secret: app-key
`, rtDir, envName, pemPath)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	type healthResp struct {
		OK      bool            `json:"ok"`
		Mode    string          `json:"mode"`
		Secrets []secret.Status `json:"secrets"`
	}

	assertNoLeak := func(rawOut string) {
		t.Helper()
		for _, sec := range []string{envSecret, pemText} {
			if strings.Contains(rawOut, sec) {
				t.Fatal("output leaked raw secret")
			}
		}
		assertOutputNoSecretLeak(t, strings.ReplaceAll(rawOut, dir, "<tmpdir>"), envSecret, pemText)
	}

	// Default mode is ram: secrets.vps mappings MUST be ignored.
	var stdout, stderr bytes.Buffer
	code := cli.RunHealth([]string{"--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health default ram failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	var ramResp healthResp
	if err := json.Unmarshal(stdout.Bytes(), &ramResp); err != nil {
		t.Fatalf("decode health JSON: %v (raw=%q)", err, stdout.String())
	}
	if !ramResp.OK || ramResp.Mode != "ram" || len(ramResp.Secrets) != 2 {
		t.Fatalf("unexpected ram health response: %+v", ramResp)
	}
	for _, st := range ramResp.Secrets {
		if st.Readiness != secret.ReadyMissing {
			t.Fatalf("expected missing in ram mode when vps ignored, got %+v", st)
		}
	}
	assertNoLeak(stdout.String() + stderr.String())

	// --vps-secrets flag overrides secrets.mode to vps for this command.
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--vps-secrets", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("health --vps-secrets failed (code=%d stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	var vpsResp healthResp
	if err := json.Unmarshal(stdout.Bytes(), &vpsResp); err != nil {
		t.Fatalf("decode health --vps-secrets JSON: %v (raw=%q)", err, stdout.String())
	}
	if !vpsResp.OK || vpsResp.Mode != "vps" || len(vpsResp.Secrets) != 2 {
		t.Fatalf("unexpected vps health response: %+v", vpsResp)
	}
	byName := map[string]secret.Status{}
	for _, st := range vpsResp.Secrets {
		byName[st.Name] = st
	}
	if byName["gh-pat"].Source != "vps_env" || byName["gh-pat"].Readiness != secret.ReadyPresent {
		t.Fatalf("expected gh-pat present from vps_env, got %+v", byName["gh-pat"])
	}
	if byName["app-key"].Source != "vps_file" || byName["app-key"].Readiness != secret.ReadyPresent {
		t.Fatalf("expected app-key present from vps_file, got %+v", byName["app-key"])
	}
	assertNoLeak(stdout.String() + stderr.String())

	// Symlink runtime_dir must fail health with JSON error envelope.
	symTarget := filepath.Join(dir, "real-rt")
	if err := os.Mkdir(symTarget, 0o700); err != nil {
		t.Fatalf("mkdir symTarget: %v", err)
	}
	symRT := filepath.Join(dir, "sym-rt")
	if err := os.Symlink(symTarget, symRT); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	symCfg := filepath.Join(dir, "sym-config.yaml")
	if err := os.WriteFile(symCfg, []byte(fmt.Sprintf("version: 2\nsecrets:\n  runtime_dir: %q\n", symRT)), 0o600); err != nil {
		t.Fatalf("write symCfg: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.RunHealth([]string{"--config", symCfg, "--json"}, &stdout, &stderr)
	assertJSONErrorEnvelope(t, code, stdout.String())
}

func TestSecretAndHealthJSONErrorEnvelopesScrubbed(t *testing.T) {
	tok := "gh" + "p_" + strings.Repeat("Z9x8C7v6B5", 4)
	skTok := "sk-" + "ant-" + "api03-" + strings.Repeat("Ab12_-", 4)
	userInfo := "x-access-token:secretPass99"
	urlSecret := "https://" + userInfo + "@github.com/acme/api.git"

	cases := []struct {
		name string
		run  func(stdout, stderr *bytes.Buffer) int
	}{
		{
			name: "secret-unknown-flag-with-token",
			run: func(stdout, stderr *bytes.Buffer) int {
				return cli.RunSecret([]string{"set", "gh-pat", "--bad=" + tok, "--json"}, strings.NewReader("v\n"), stdout, stderr)
			},
		},
		{
			name: "secret-unknown-flag-with-url-userinfo",
			run: func(stdout, stderr *bytes.Buffer) int {
				return cli.RunSecret([]string{"import", "--bad=" + urlSecret, "--json"}, strings.NewReader("a=b\n"), stdout, stderr)
			},
		},
		{
			name: "health-missing-config-with-token",
			run: func(stdout, stderr *bytes.Buffer) int {
				return cli.RunHealth([]string{"--config", filepath.Join(t.TempDir(), skTok+".yaml"), "--json"}, stdout, stderr)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := tc.run(&stdout, &stderr)
			assertJSONErrorEnvelope(t, code, stdout.String())
			assertOutputNoSecretLeak(t, stdout.String()+stderr.String(), tok, skTok, userInfo, "secretPass99")
		})
	}
}
