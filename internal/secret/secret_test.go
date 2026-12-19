package secret_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func generateTestRSAPEM(t *testing.T, pkcs8 bool) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	if pkcs8 {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "PRI" + "VATE KEY", Bytes: der}))
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRI" + "VATE KEY", Bytes: der}))
}

func assertNoLeak(t *testing.T, output string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(output, sec) {
			t.Fatalf("output leaked raw secret %q", sec)
		}
		sum := sha256.Sum256([]byte(sec))
		digest := hex.EncodeToString(sum[:])
		if strings.Contains(output, digest) || strings.Contains(output, digest[:16]) {
			t.Fatalf("output leaked secret hash")
		}
		if len(sec) >= 10 {
			n := strconv.Itoa(len(sec))
			if strings.Contains(output, "len="+n) || strings.Contains(output, "length="+n) || strings.Contains(output, "bytes="+n) {
				t.Fatalf("output leaked secret length %s: %q", n, output)
			}
		}
	}
}

func TestValidateName(t *testing.T) {
	valid := []string{
		"a",
		"Z",
		"0",
		"A9_.-z",
		"gh-app-key",
		"github_pat.1",
		strings.Repeat("a", 64),
	}
	for _, name := range valid {
		if err := secret.ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"-leading-dash",
		".leading-dot",
		"_leading-underscore",
		"has..dotdot",
		"..",
		"bad/slash",
		"bad\\backslash",
		"bad space",
		"bad:colon",
		"bad$dollar",
		strings.Repeat("a", 65),
	}
	for _, name := range invalid {
		if err := secret.ValidateName(name); err == nil {
			t.Errorf("ValidateName(%q) expected error, got nil", name)
		}
	}
}

func TestReadLimitedAndNormalizeValue(t *testing.T) {
	exact := bytes.Repeat([]byte("x"), 1<<20)
	got, err := secret.ReadLimited(bytes.NewReader(exact))
	if err != nil {
		t.Fatalf("ReadLimited exact 1 MiB failed: %v", err)
	}
	if len(got) != 1<<20 {
		t.Fatalf("ReadLimited len = %d, want %d", len(got), 1<<20)
	}

	oversize := bytes.Repeat([]byte("x"), (1<<20)+1)
	if _, err := secret.ReadLimited(bytes.NewReader(oversize)); err == nil {
		t.Fatal("ReadLimited expected error for 1 MiB + 1 byte")
	}

	normCases := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{
			name: "crlf-and-trailing-newlines",
			raw:  "line1\r\nline2\r\n\n\r",
			want: "line1\nline2",
		},
		{
			name: "preserve-leading-and-internal-spaces-and-newlines",
			raw:  "  lead space  \r\n  internal  line  \r\n",
			want: "  lead space  \n  internal  line  ",
		},
		{
			name: "pem-crlf-normalized",
			raw:  "header\r\nbody1\r\nbody2\r\nfooter\r\n",
			want: "header\nbody1\nbody2\nfooter",
		},
		{
			name:    "empty",
			raw:     "",
			wantErr: true,
		},
		{
			name:    "newlines-only",
			raw:     "\r\n\n\r",
			wantErr: true,
		},
	}

	for _, tc := range normCases {
		t.Run(tc.name, func(t *testing.T) {
			norm, err := secret.NormalizeValue([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizeValue(%q) expected error", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeValue(%q) unexpected error: %v", tc.raw, err)
			}
			if string(norm) != tc.want {
				t.Fatalf("NormalizeValue = %q, want %q", string(norm), tc.want)
			}
		})
	}
}

func TestParseImportFormats(t *testing.T) {
	t.Run("env", func(t *testing.T) {
		input := "# comment line\r\n\r\nKEY_ONE=alpha beta\r\nexport KEY_TWO=\"quoted value\"\nKEY_THREE='single-val'\n"
		items, err := secret.ParseImport("env", []byte(input))
		if err != nil {
			t.Fatalf("ParseImport(env) failed: %v", err)
		}
		if len(items) != 3 || string(items["KEY_ONE"]) != "alpha beta" || string(items["KEY_TWO"]) != "quoted value" || string(items["KEY_THREE"]) != "single-val" {
			t.Fatalf("unexpected env import map: %v", items)
		}
	})

	t.Run("json-preserves-multiline", func(t *testing.T) {
		input := `{"app_key":"line1\nline2\nline3","pat_tok":"token-value-123"}`
		items, err := secret.ParseImport("json", []byte(input))
		if err != nil {
			t.Fatalf("ParseImport(json) failed: %v", err)
		}
		if string(items["app_key"]) != "line1\nline2\nline3" || string(items["pat_tok"]) != "token-value-123" {
			t.Fatalf("unexpected json import map: %v", items)
		}
	})

	t.Run("auto-detects-json-and-env", func(t *testing.T) {
		jsonItems, err := secret.ParseImport("auto", []byte("  \n{\"k1\":\"v1-secret\"}"))
		if err != nil || string(jsonItems["k1"]) != "v1-secret" {
			t.Fatalf("auto JSON failed: items=%v err=%v", jsonItems, err)
		}
		envItems, err := secret.ParseImport("auto", []byte("k1=v1-secret\n"))
		if err != nil || string(envItems["k1"]) != "v1-secret" {
			t.Fatalf("auto env failed: items=%v err=%v", envItems, err)
		}
	})

	invalid := []struct {
		name   string
		format string
		raw    string
	}{
		{"unknown-format", "yaml", "a: b\n"},
		{"env-invalid-name", "env", "-bad=val\n"},
		{"env-dotdot-name", "env", "a..b=val\n"},
		{"env-empty-val", "env", "good=\n"},
		{"env-missing-eq", "env", "no_equals\n"},
		{"json-non-string", "json", `{"k1":42}`},
		{"json-empty-val", "json", `{"k1":""}`},
		{"json-invalid-name", "json", `{"bad..name":"val"}`},
		{"json-array", "json", `["a","b"]`},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := secret.ParseImport(tc.format, []byte(tc.raw)); err == nil {
				t.Fatalf("ParseImport(%s) expected error for %s", tc.format, tc.name)
			}
		})
	}
}

func TestMemoryStoreWriteOnlyAndStatus(t *testing.T) {
	ctx := context.Background()
	store := secret.NewMemoryStore()

	statuses, err := store.Status(ctx, []string{"gh-pat", "missing-key"})
	if err != nil {
		t.Fatalf("initial Status failed: %v", err)
	}
	if len(statuses) != 2 ||
		statuses[0].Name != "gh-pat" || statuses[0].Source != "memory" || statuses[0].Readiness != secret.ReadyMissing ||
		statuses[1].Name != "missing-key" || statuses[1].Source != "memory" || statuses[1].Readiness != secret.ReadyMissing {
		t.Fatalf("unexpected initial statuses: %+v", statuses)
	}

	if err := store.Set(ctx, "gh-pat", []byte("memory-secret-value-1")); err != nil {
		t.Fatalf("MemoryStore.Set failed: %v", err)
	}
	if err := store.Import(ctx, map[string][]byte{
		"lin-key": []byte("memory-secret-value-2"),
	}); err != nil {
		t.Fatalf("MemoryStore.Import failed: %v", err)
	}

	statuses, err = store.Status(ctx, []string{"gh-pat", "lin-key", "missing-key"})
	if err != nil {
		t.Fatalf("Status after Set/Import failed: %v", err)
	}
	if statuses[0].Readiness != secret.ReadyPresent || statuses[1].Readiness != secret.ReadyPresent || statuses[2].Readiness != secret.ReadyMissing {
		t.Fatalf("unexpected statuses after Set/Import: %+v", statuses)
	}

	if err := store.Set(ctx, "../bad", []byte("val")); err == nil {
		t.Fatal("MemoryStore.Set expected error for invalid name")
	}
	if err := store.Set(ctx, "gh-pat", nil); err == nil {
		t.Fatal("MemoryStore.Set expected error for empty value")
	}
	if err := store.Import(ctx, map[string][]byte{"good": []byte("v12345678"), "-bad": []byte("v2")}); err == nil {
		t.Fatal("MemoryStore.Import expected error when any entry is invalid")
	}
}

func TestEnsureRuntimeDirSecurity(t *testing.T) {
	base := t.TempDir()

	created := filepath.Join(base, "runtime")
	if err := secret.EnsureRuntimeDir(created); err != nil {
		t.Fatalf("EnsureRuntimeDir create failed: %v", err)
	}
	info, err := os.Lstat(created)
	if err != nil {
		t.Fatalf("Lstat created runtime_dir: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("unexpected runtime_dir mode %v", info.Mode())
	}

	permissive := filepath.Join(base, "permissive")
	if err := os.Mkdir(permissive, 0o755); err != nil {
		t.Fatalf("mkdir permissive: %v", err)
	}
	if err := secret.EnsureRuntimeDir(permissive); err != nil {
		t.Fatalf("EnsureRuntimeDir harden failed: %v", err)
	}
	info, _ = os.Lstat(permissive)
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("expected runtime_dir hardened to 0700, got %o", info.Mode().Perm())
	}

	link := filepath.Join(base, "rt-link")
	if err := os.Symlink(created, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := secret.EnsureRuntimeDir(link); err == nil {
		t.Fatal("EnsureRuntimeDir must reject symlink runtime_dir")
	}

	regularFile := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := secret.EnsureRuntimeDir(regularFile); err == nil {
		t.Fatal("EnsureRuntimeDir must reject non-directory runtime_dir")
	}
}

func TestTmpfsStoreBehavior(t *testing.T) {
	ctx := context.Background()

	nonTmpfs := filepath.Join(t.TempDir(), "host-rt")
	if !secret.IsTmpfs(filepath.Dir(nonTmpfs)) {
		store, err := secret.NewTmpfsStore(nonTmpfs)
		if err == nil {
			err = store.Set(ctx, "gh-pat", []byte("must-not-hit-host-disk"))
		}
		if err == nil {
			t.Fatal("TmpfsStore must refuse to write on non-tmpfs directory")
		}
		if _, statErr := os.Stat(filepath.Join(nonTmpfs, "secrets")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("TmpfsStore created secrets dir on non-tmpfs host disk (stat err=%v)", statErr)
		}
	}

	if runtime.GOOS != "linux" || !secret.IsTmpfs("/dev/shm") {
		return
	}

	shmRoot, err := os.MkdirTemp("/dev/shm", "auto-review-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shmRoot) })

	rtDir := filepath.Join(shmRoot, "rt")
	ts, err := secret.NewTmpfsStore(rtDir)
	if err != nil {
		t.Fatalf("NewTmpfsStore on tmpfs failed: %v", err)
	}
	if err := ts.Set(ctx, "gh-pat", []byte("tmpfs-secret-alpha")); err != nil {
		t.Fatalf("TmpfsStore.Set failed: %v", err)
	}
	if err := ts.Import(ctx, map[string][]byte{
		"lin-key": []byte("tmpfs-secret-beta"),
	}); err != nil {
		t.Fatalf("TmpfsStore.Import failed: %v", err)
	}

	secretsDir := filepath.Join(rtDir, "secrets")
	dirInfo, err := os.Lstat(secretsDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("secrets dir mode = %v (err=%v), want 0700", dirInfo, err)
	}
	fileInfo, err := os.Lstat(filepath.Join(secretsDir, "gh-pat"))
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("secret file mode = %v (err=%v), want 0600", fileInfo, err)
	}

	// Reject symlink secret files on both Set and Status.
	decoy := filepath.Join(shmRoot, "decoy")
	if err := os.WriteFile(decoy, []byte("decoy"), 0o600); err != nil {
		t.Fatalf("write decoy: %v", err)
	}
	if err := os.Symlink(decoy, filepath.Join(secretsDir, "sym-secret")); err != nil {
		t.Fatalf("symlink secret: %v", err)
	}
	if err := ts.Set(ctx, "sym-secret", []byte("new-value-123")); err == nil {
		t.Fatal("TmpfsStore.Set must reject symlink target")
	}

	// Bad permissions or empty file reports ReadyInvalid.
	if err := os.WriteFile(filepath.Join(secretsDir, "bad-perm"), []byte("val-12345"), 0o644); err != nil {
		t.Fatalf("write bad-perm: %v", err)
	}

	statuses, err := ts.Status(ctx, []string{"gh-pat", "lin-key", "sym-secret", "bad-perm", "missing-key"})
	if err != nil {
		t.Fatalf("TmpfsStore.Status failed: %v", err)
	}
	want := []struct {
		name string
		r    secret.Readiness
	}{
		{"gh-pat", secret.ReadyPresent},
		{"lin-key", secret.ReadyPresent},
		{"sym-secret", secret.ReadyInvalid},
		{"bad-perm", secret.ReadyInvalid},
		{"missing-key", secret.ReadyMissing},
	}
	if len(statuses) != len(want) {
		t.Fatalf("Status len = %d, want %d", len(statuses), len(want))
	}
	for i, w := range want {
		if statuses[i].Name != w.name || statuses[i].Source != "tmpfs" || statuses[i].Readiness != w.r {
			t.Errorf("status[%d] = %+v, want name=%s source=tmpfs readiness=%s", i, statuses[i], w.name, w.r)
		}
	}

	// Regression: Import must short-circuit when runtimeDir becomes a symlink and must not create secrets in symlink target.
	symParent := filepath.Join(shmRoot, "sym-parent")
	symTarget := filepath.Join(shmRoot, "sym-target")
	if err := os.MkdirAll(symParent, 0o700); err != nil {
		t.Fatalf("mkdir symParent: %v", err)
	}
	if err := os.MkdirAll(symTarget, 0o700); err != nil {
		t.Fatalf("mkdir symTarget: %v", err)
	}
	symRT := filepath.Join(symParent, "rt")
	tsSym, err := secret.NewTmpfsStore(symRT)
	if err != nil {
		t.Fatalf("NewTmpfsStore symRT: %v", err)
	}
	if err := os.RemoveAll(symRT); err != nil {
		t.Fatalf("RemoveAll symRT: %v", err)
	}
	if err := os.Symlink(symTarget, symRT); err != nil {
		t.Fatalf("symlink symRT: %v", err)
	}
	if err := tsSym.Import(ctx, map[string][]byte{"k1": []byte("secret-value-123")}); err == nil {
		t.Fatal("TmpfsStore.Import must fail when runtimeDir is a symlink")
	}
	if _, statErr := os.Lstat(filepath.Join(symTarget, "secrets")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("TmpfsStore.Import created secrets dir inside symlink target (stat err=%v)", statErr)
	}

	rtSecretsSym := filepath.Join(shmRoot, "rt-secrets-sym")
	symSecretsTarget := filepath.Join(shmRoot, "sym-secrets-target")
	if err := os.MkdirAll(symSecretsTarget, 0o700); err != nil {
		t.Fatalf("mkdir symSecretsTarget: %v", err)
	}
	tsSecretsSym, err := secret.NewTmpfsStore(rtSecretsSym)
	if err != nil {
		t.Fatalf("NewTmpfsStore rtSecretsSym: %v", err)
	}
	if err := os.Symlink(symSecretsTarget, filepath.Join(rtSecretsSym, "secrets")); err != nil {
		t.Fatalf("symlink secretsDir: %v", err)
	}
	if err := tsSecretsSym.Import(ctx, map[string][]byte{"k1": []byte("secret-value-123")}); err == nil {
		t.Fatal("TmpfsStore.Import must fail when secretsDir is a symlink")
	}
	if entries, err := os.ReadDir(symSecretsTarget); err != nil || len(entries) != 0 {
		t.Fatalf("TmpfsStore.Import wrote into symlinked secretsDir target: entries=%v err=%v", entries, err)
	}

	// Regression: Import failure must preserve existing valid secret targets and leave zero temp files.
	origVal := "original-gh-pat-secret-value"
	if err := ts.Set(ctx, "gh-pat", []byte(origVal)); err != nil {
		t.Fatalf("reset gh-pat: %v", err)
	}
	keepNames := []string{"keep-0", "keep-1", "keep-2", "keep-3", "keep-4"}
	for _, kn := range keepNames {
		if err := ts.Set(ctx, kn, []byte("orig-"+kn)); err != nil {
			t.Fatalf("seed %s: %v", kn, err)
		}
	}
	for round := 0; round < 3; round++ {
		batch := map[string][]byte{
			"gh-pat":     []byte("should-not-overwrite-pat"),
			"sym-secret": []byte("should-fail-symlink"),
		}
		for _, kn := range keepNames {
			batch[kn] = []byte("should-not-overwrite-" + kn)
		}
		if err := ts.Import(ctx, batch); err == nil {
			t.Fatalf("round %d: TmpfsStore.Import expected error with symlink target", round)
		}
	}
	gotPat, err := os.ReadFile(filepath.Join(secretsDir, "gh-pat"))
	if err != nil || string(gotPat) != origVal {
		t.Fatalf("existing secret target overwritten on failed Import: got=%q (err=%v), want=%q", string(gotPat), err, origVal)
	}
	for _, kn := range keepNames {
		gotKeep, err := os.ReadFile(filepath.Join(secretsDir, kn))
		if err != nil || string(gotKeep) != "orig-"+kn {
			t.Fatalf("existing secret %s overwritten on failed Import: got=%q (err=%v)", kn, string(gotKeep), err)
		}
	}
	entries, err := os.ReadDir(secretsDir)
	if err != nil {
		t.Fatalf("ReadDir secretsDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("leftover temp file in secretsDir after failed Import: %s", e.Name())
		}
	}
}

func TestVPSStoreBehavior(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	pemText := generateTestRSAPEM(t, false)
	keyFile := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyFile, []byte(pemText), 0o600); err != nil {
		t.Fatalf("write pem file: %v", err)
	}
	emptyFile := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	symFile := filepath.Join(dir, "sym.pem")
	if err := os.Symlink(keyFile, symFile); err != nil {
		t.Fatalf("symlink pem: %v", err)
	}

	envKey := "AUTO_REVIEW_TEST_VPS_PAT"
	t.Setenv(envKey, "vps-env-secret-value")

	var warnBuf bytes.Buffer
	store := secret.NewVPSStore(model.VPSConfig{
		Env: map[string]string{
			"gh-pat":      envKey,
			"missing-env": "AUTO_REVIEW_TEST_VPS_UNSET",
		},
		Files: map[string]string{
			"app-key":      keyFile,
			"missing-file": filepath.Join(dir, "absent.pem"),
			"empty-file":   emptyFile,
			"sym-file":     symFile,
		},
	}, &warnBuf)

	statuses, err := store.Status(ctx, []string{"gh-pat", "missing-env", "app-key", "missing-file", "empty-file", "sym-file"})
	if err != nil {
		t.Fatalf("VPSStore.Status failed: %v", err)
	}
	want := []secret.Status{
		{Name: "gh-pat", Source: "vps_env", Readiness: secret.ReadyPresent},
		{Name: "missing-env", Source: "vps_env", Readiness: secret.ReadyMissing},
		{Name: "app-key", Source: "vps_file", Readiness: secret.ReadyPresent},
		{Name: "missing-file", Source: "vps_file", Readiness: secret.ReadyMissing},
		{Name: "empty-file", Source: "vps_file", Readiness: secret.ReadyInvalid},
		{Name: "sym-file", Source: "vps_file", Readiness: secret.ReadyInvalid},
	}
	for i, w := range want {
		if statuses[i] != w {
			t.Errorf("status[%d] = %+v, want %+v", i, statuses[i], w)
		}
	}

	// VPSStore.Set updates in-memory overlay and logs warning without modifying host env or files.
	if err := store.Set(ctx, "app-key", []byte("refreshed-oauth-overlay-token")); err != nil {
		t.Fatalf("VPSStore.Set failed: %v", err)
	}
	if err := store.Import(ctx, map[string][]byte{"gh-pat": []byte("overlay-pat-token")}); err != nil {
		t.Fatalf("VPSStore.Import failed: %v", err)
	}
	if strings.TrimSpace(warnBuf.String()) == "" {
		t.Fatal("VPSStore.Set/Import expected warning output")
	}
	if got := os.Getenv(envKey); got != "vps-env-secret-value" {
		t.Fatalf("host env mutated by VPSStore.Set: got %q", got)
	}
	rawFile, err := os.ReadFile(keyFile)
	if err != nil || string(rawFile) != pemText {
		t.Fatalf("host file mutated by VPSStore.Set")
	}
}

func TestScrubberRedactionAndNoLeakage(t *testing.T) {
	ctx := context.Background()
	store := secret.NewMemoryStore()

	heldEight := "eightch8"
	heldLong := "super-secret-value-alpha-99"
	shortIgnored := "short12"
	multilineSec := "multiline-secret-line-16\ntiny\nanother-secret-line-22"
	rsaPEM := generateTestRSAPEM(t, true)

	for name, val := range map[string]string{
		"s8":    heldEight,
		"slong": heldLong,
		"sshrt": shortIgnored,
		"sline": multilineSec,
		"spem":  rsaPEM,
	} {
		if err := store.Set(ctx, name, []byte(val)); err != nil {
			t.Fatalf("store.Set(%s): %v", name, err)
		}
	}

	// Build token fixtures dynamically so scripts/scan.py never flags static literals.
	ghpTok := "gh" + "p_" + strings.Repeat("A1b2C3d4E5", 4)
	ghoTok := "gh" + "o_" + strings.Repeat("Z9y8X7w6V5", 4)
	ghPatTok := "github_" + "pat_" + strings.Repeat("11AA22BB", 4)
	skAntTok := "sk-" + "ant-" + "api03-" + strings.Repeat("xyZ9_-", 4)
	linAPITok := "lin_" + "api_" + "AbCdEf1234567890"
	linOAuthTok := "lin_" + "oauth_" + "AbCd.Ef_12-34567890"
	ya29Tok := "ya29." + "a0AbCdEf1234567890_.-xyz"
	bearerTok := "myBearerSecretTokenValue98765"
	urlUserInfo := "x-access-token:urlPassSecret42"
	pemPKCS8Marker := "-----BEGIN " + "PRIVATE KEY-----"
	pemRSAMarker := "-----BEGIN RSA " + "PRIVATE KEY-----"
	pemECMarker := "-----BEGIN EC " + "PRIVATE KEY-----"

	scrubber := store.Scrubber()
	input := strings.Join([]string{
		"held8=" + heldEight,
		"heldLong=" + heldLong,
		"short=" + shortIgnored,
		"line1=multiline-secret-line-16",
		"line3=another-secret-line-22",
		"tiny=tiny",
		"pem=" + rsaPEM,
		"markers=" + pemPKCS8Marker + "|" + pemRSAMarker + "|" + pemECMarker,
		"url=https://" + urlUserInfo + "@github.com/acme/api.git",
		"ghp=" + ghpTok,
		"gho=" + ghoTok,
		"ghpat=" + ghPatTok,
		"skant=" + skAntTok,
		"linapi=" + linAPITok,
		"linoauth=" + linOAuthTok,
		"ya29=" + ya29Tok,
		"auth=Bearer " + bearerTok,
	}, "\n")

	scrubbed := scrubber.Scrub(input)
	assertNoLeak(t, scrubbed,
		heldEight,
		heldLong,
		"multiline-secret-line-16",
		"another-secret-line-22",
		rsaPEM,
		pemPKCS8Marker,
		pemRSAMarker,
		pemECMarker,
		urlUserInfo,
		"urlPassSecret42",
		ghpTok,
		ghoTok,
		ghPatTok,
		skAntTok,
		linAPITok,
		linOAuthTok,
		ya29Tok,
		bearerTok,
	)

	// Values shorter than 8 bytes and short lines (<16) of multiline secrets should not blanket-redact benign text.
	if !strings.Contains(scrubbed, "short="+shortIgnored) {
		t.Fatalf("short (<8) secret should not be redacted globally: %s", scrubbed)
	}
	if !strings.Contains(scrubbed, "tiny=tiny") {
		t.Fatalf("short (<16) multiline line should not be redacted globally: %s", scrubbed)
	}

	// Standalone NewScrubber() without a store must also redact all static token/URL/PEM patterns.
	standalone := secret.NewScrubber().Scrub(fmt.Sprintf("err: %s %s https://%s@example.com/r", ghpTok, skAntTok, urlUserInfo))
	assertNoLeak(t, standalone, ghpTok, skAntTok, urlUserInfo, "urlPassSecret42")
}

var (
	_ secret.Store = (*secret.MemoryStore)(nil)
	_ secret.Store = (*secret.TmpfsStore)(nil)
	_ secret.Store = (*secret.VPSStore)(nil)
)

func TestMemoryStoreResolveAndGeneration(t *testing.T) {
	ctx := context.Background()
	store := secret.NewMemoryStore()

	if val, ok := store.Resolve(ctx, "gh-pat"); ok || len(val) != 0 {
		t.Fatalf("Resolve missing key = (%q, %v), want (empty, false)", string(val), ok)
	}
	if val, ok := store.Resolve(ctx, "../bad"); ok || len(val) != 0 {
		t.Fatalf("Resolve invalid key = (%q, %v), want (empty, false)", string(val), ok)
	}
	if g := store.Generation("gh-pat"); g != 0 {
		t.Fatalf("initial Generation = %d, want 0", g)
	}

	if err := store.Set(ctx, "gh-pat", []byte("pat-alpha-1\r\n")); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	val, ok := store.Resolve(ctx, "gh-pat")
	if !ok || string(val) != "pat-alpha-1" {
		t.Fatalf("Resolve after Set = (%q, %v), want (%q, true)", string(val), ok, "pat-alpha-1")
	}
	gen1 := store.Generation("gh-pat")
	if gen1 == 0 {
		t.Fatal("Generation after first Set must be > 0")
	}

	// Mutating the returned slice must not mutate the stored secret.
	val[0] = 'X'
	val2, ok := store.Resolve(ctx, "gh-pat")
	if !ok || string(val2) != "pat-alpha-1" {
		t.Fatalf("Resolve after caller mutation = (%q, %v), want (%q, true)", string(val2), ok, "pat-alpha-1")
	}

	if err := store.Set(ctx, "gh-pat", []byte("pat-alpha-2")); err != nil {
		t.Fatalf("second Set failed: %v", err)
	}
	val, ok = store.Resolve(ctx, "gh-pat")
	if !ok || string(val) != "pat-alpha-2" {
		t.Fatalf("Resolve after second Set = (%q, %v), want (%q, true)", string(val), ok, "pat-alpha-2")
	}
	gen2 := store.Generation("gh-pat")
	if gen2 <= gen1 {
		t.Fatalf("Generation did not increment on Set: gen1=%d gen2=%d", gen1, gen2)
	}
	if store.Generation("other-sec") != 0 {
		t.Fatalf("unrelated key Generation = %d, want 0", store.Generation("other-sec"))
	}

	if err := store.Import(ctx, map[string][]byte{
		"gh-pat":    []byte("pat-alpha-3"),
		"other-sec": []byte("other-val-1"),
	}); err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	val, ok = store.Resolve(ctx, "gh-pat")
	if !ok || string(val) != "pat-alpha-3" {
		t.Fatalf("Resolve gh-pat after Import = (%q, %v), want (%q, true)", string(val), ok, "pat-alpha-3")
	}
	otherVal, ok := store.Resolve(ctx, "other-sec")
	if !ok || string(otherVal) != "other-val-1" {
		t.Fatalf("Resolve other-sec after Import = (%q, %v), want (%q, true)", string(otherVal), ok, "other-val-1")
	}
	gen3 := store.Generation("gh-pat")
	if gen3 <= gen2 {
		t.Fatalf("Generation did not increment on Import: gen2=%d gen3=%d", gen2, gen3)
	}
	if store.Generation("other-sec") == 0 {
		t.Fatal("other-sec Generation after Import must be > 0")
	}

	// Failed Set/Import must preserve value and generation.
	if err := store.Set(ctx, "gh-pat", nil); err == nil {
		t.Fatal("expected error for empty Set")
	}
	if store.Generation("gh-pat") != gen3 {
		t.Fatalf("Generation changed after failed Set: got %d, want %d", store.Generation("gh-pat"), gen3)
	}
}

func TestTmpfsStoreResolveAndGeneration(t *testing.T) {
	if runtime.GOOS != "linux" || !secret.IsTmpfs("/dev/shm") {
		return
	}
	ctx := context.Background()
	shmRoot, err := os.MkdirTemp("/dev/shm", "auto-review-resolve-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shmRoot) })

	rtDir := filepath.Join(shmRoot, "rt")
	ts, err := secret.NewTmpfsStore(rtDir)
	if err != nil {
		t.Fatalf("NewTmpfsStore failed: %v", err)
	}

	if val, ok := ts.Resolve(ctx, "gh-pat"); ok || len(val) != 0 {
		t.Fatalf("Resolve missing tmpfs key = (%q, %v), want (empty, false)", string(val), ok)
	}
	if g := ts.Generation("gh-pat"); g != 0 {
		t.Fatalf("initial tmpfs Generation = %d, want 0", g)
	}

	if err := ts.Set(ctx, "gh-pat", []byte("tmpfs-alpha-1\r\n")); err != nil {
		t.Fatalf("TmpfsStore.Set failed: %v", err)
	}
	val, ok := ts.Resolve(ctx, "gh-pat")
	if !ok || string(val) != "tmpfs-alpha-1" {
		t.Fatalf("Resolve after Set = (%q, %v), want (%q, true)", string(val), ok, "tmpfs-alpha-1")
	}
	gen1 := ts.Generation("gh-pat")
	if gen1 == 0 {
		t.Fatal("tmpfs Generation after Set must be > 0")
	}

	if err := ts.Set(ctx, "gh-pat", []byte("tmpfs-alpha-2")); err != nil {
		t.Fatalf("second TmpfsStore.Set failed: %v", err)
	}
	val, ok = ts.Resolve(ctx, "gh-pat")
	if !ok || string(val) != "tmpfs-alpha-2" {
		t.Fatalf("Resolve after second Set = (%q, %v), want (%q, true)", string(val), ok, "tmpfs-alpha-2")
	}
	gen2 := ts.Generation("gh-pat")
	if gen2 <= gen1 {
		t.Fatalf("tmpfs Generation did not increment on Set: gen1=%d gen2=%d", gen1, gen2)
	}

	if err := ts.Import(ctx, map[string][]byte{
		"gh-pat":    []byte("tmpfs-alpha-3"),
		"batch-sec": []byte("tmpfs-batch-1"),
	}); err != nil {
		t.Fatalf("TmpfsStore.Import failed: %v", err)
	}
	gen3 := ts.Generation("gh-pat")
	if gen3 <= gen2 || ts.Generation("batch-sec") == 0 {
		t.Fatalf("tmpfs Generation did not increment on Import: gen2=%d gen3=%d batch=%d", gen2, gen3, ts.Generation("batch-sec"))
	}

	// Fresh TmpfsStore instance on the same tmpfs directory resolves persisted secrets.
	reopened, err := secret.NewTmpfsStore(rtDir)
	if err != nil {
		t.Fatalf("reopen TmpfsStore failed: %v", err)
	}
	gotReopened, ok := reopened.Resolve(ctx, "gh-pat")
	if !ok || string(gotReopened) != "tmpfs-alpha-3" {
		t.Fatalf("reopened Resolve = (%q, %v), want (%q, true)", string(gotReopened), ok, "tmpfs-alpha-3")
	}

	// Bad file permissions or symlink must fail Resolve cleanly.
	secretsDir := filepath.Join(rtDir, "secrets")
	if err := os.WriteFile(filepath.Join(secretsDir, "bad-perm"), []byte("bad-perm-val"), 0o644); err != nil {
		t.Fatalf("write bad-perm: %v", err)
	}
	if val, ok := reopened.Resolve(ctx, "bad-perm"); ok || len(val) != 0 {
		t.Fatalf("Resolve bad-perm = (%q, %v), want (empty, false)", string(val), ok)
	}
	decoy := filepath.Join(shmRoot, "decoy")
	if err := os.WriteFile(decoy, []byte("decoy-val"), 0o600); err != nil {
		t.Fatalf("write decoy: %v", err)
	}
	if err := os.Symlink(decoy, filepath.Join(secretsDir, "sym-key")); err != nil {
		t.Fatalf("symlink sym-key: %v", err)
	}
	if val, ok := reopened.Resolve(ctx, "sym-key"); ok || len(val) != 0 {
		t.Fatalf("Resolve symlink = (%q, %v), want (empty, false)", string(val), ok)
	}
}

func TestVPSStoreResolveAndGeneration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	pemText := strings.TrimRight(generateTestRSAPEM(t, false), "\r\n")
	keyFile := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyFile, []byte(pemText+"\n"), 0o600); err != nil {
		t.Fatalf("write pem file: %v", err)
	}
	emptyFile := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	symFile := filepath.Join(dir, "sym.pem")
	if err := os.Symlink(keyFile, symFile); err != nil {
		t.Fatalf("symlink pem: %v", err)
	}

	envKey := "AUTO_REVIEW_TEST_VPS_RESOLVE_PAT"
	t.Setenv(envKey, "vps-env-token-value")

	var warnBuf bytes.Buffer
	store := secret.NewVPSStore(model.VPSConfig{
		Env: map[string]string{
			"gh-pat":      envKey,
			"missing-env": "AUTO_REVIEW_TEST_VPS_RESOLVE_UNSET",
		},
		Files: map[string]string{
			"app-key":      keyFile,
			"missing-file": filepath.Join(dir, "absent.pem"),
			"empty-file":   emptyFile,
			"sym-file":     symFile,
		},
	}, &warnBuf)

	gotPat, ok := store.Resolve(ctx, "gh-pat")
	if !ok || string(gotPat) != "vps-env-token-value" {
		t.Fatalf("Resolve vps_env = (%q, %v), want (%q, true)", string(gotPat), ok, "vps-env-token-value")
	}
	gotKey, ok := store.Resolve(ctx, "app-key")
	if !ok || strings.TrimRight(string(gotKey), "\r\n") != pemText {
		t.Fatalf("Resolve vps_file = (%q, %v), want pemText, true", string(gotKey), ok)
	}
	for _, missing := range []string{"missing-env", "missing-file", "empty-file", "sym-file", "unmapped"} {
		if v, ok := store.Resolve(ctx, missing); ok || len(v) != 0 {
			t.Fatalf("Resolve(%q) = (%q, %v), want (empty, false)", missing, string(v), ok)
		}
	}

	genPat0 := store.Generation("gh-pat")
	genApp0 := store.Generation("app-key")

	if err := store.Set(ctx, "gh-pat", []byte("overlay-token-1")); err != nil {
		t.Fatalf("VPSStore.Set failed: %v", err)
	}
	gotPat, ok = store.Resolve(ctx, "gh-pat")
	if !ok || string(gotPat) != "overlay-token-1" {
		t.Fatalf("Resolve after VPS Set = (%q, %v), want (%q, true)", string(gotPat), ok, "overlay-token-1")
	}
	genPat1 := store.Generation("gh-pat")
	if genPat1 <= genPat0 {
		t.Fatalf("VPS Generation did not increment on Set: gen0=%d gen1=%d", genPat0, genPat1)
	}

	if err := store.Import(ctx, map[string][]byte{
		"gh-pat":  []byte("overlay-token-2"),
		"app-key": []byte("overlay-app-2"),
	}); err != nil {
		t.Fatalf("VPSStore.Import failed: %v", err)
	}
	gotPat, ok = store.Resolve(ctx, "gh-pat")
	if !ok || string(gotPat) != "overlay-token-2" {
		t.Fatalf("Resolve gh-pat after VPS Import = (%q, %v), want (%q, true)", string(gotPat), ok, "overlay-token-2")
	}
	gotKey, ok = store.Resolve(ctx, "app-key")
	if !ok || string(gotKey) != "overlay-app-2" {
		t.Fatalf("Resolve app-key after VPS Import = (%q, %v), want (%q, true)", string(gotKey), ok, "overlay-app-2")
	}
	genPat2 := store.Generation("gh-pat")
	genApp2 := store.Generation("app-key")
	if genPat2 <= genPat1 || genApp2 <= genApp0 {
		t.Fatalf("VPS Generation did not increment on Import: pat %d->%d, app %d->%d", genPat1, genPat2, genApp0, genApp2)
	}
	if os.Getenv(envKey) != "vps-env-token-value" {
		t.Fatalf("host env modified: %q", os.Getenv(envKey))
	}
	if rawFile, err := os.ReadFile(keyFile); err != nil || string(rawFile) != pemText+"\n" {
		t.Fatalf("host file modified (err=%v)", err)
	}
}
