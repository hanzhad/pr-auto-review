package harness_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type stubHarness struct{}

func (*stubHarness) Name() string         { return "stub" }
func (*stubHarness) Aliases() []string    { return []string{"s"} }
func (*stubHarness) Models() []string     { return []string{"default"} }
func (*stubHarness) DefaultModel() string { return "default" }
func (*stubHarness) Probe(context.Context) error {
	return nil
}
func (*stubHarness) ResolveModel(raw string) (harness.ResolvedModel, error) {
	return harness.ResolvedModel{Alias: raw, ID: raw}, nil
}
func (*stubHarness) Execute(context.Context, harness.InvocationRequest) (harness.ReviewOutput, error) {
	return harness.ReviewOutput{}, nil
}
func (*stubHarness) ParseVerdict(reviewText string) model.Verdict {
	return harness.ParseVerdict(reviewText)
}
func (*stubHarness) ExtractError(stdout, stderr []byte) string {
	return harness.PlainError(nil, stdout, stderr)
}

var _ harness.Harness = (*stubHarness)(nil)

func TestResolvedModelAndHarnessInterface(t *testing.T) {
	var h harness.Harness = &stubHarness{}
	rm, err := h.ResolveModel("sonnet")
	if err != nil {
		t.Fatalf("ResolveModel: %v", err)
	}
	if rm.Alias != "sonnet" || rm.ID != "sonnet" || rm.Effort != "" {
		t.Fatalf("unexpected ResolvedModel: %+v", rm)
	}
	if err := h.Probe(context.Background()); err != nil {
		t.Fatalf("Probe: %v", err)
	}
}

func TestFaultLatchLifecycleAndScrubbing(t *testing.T) {
	ctx := context.Background()
	rtDir := filepath.Join(t.TempDir(), "runtime")

	store := secret.NewMemoryStore()
	oauth1 := "oauth-secret-one-" + strings.Repeat("A1", 10)
	if err := store.Set(ctx, "claude-oauth", []byte(oauth1)); err != nil {
		t.Fatalf("store.Set(1): %v", err)
	}
	credKey1 := fmt.Sprintf("gen:%d", store.Generation("claude-oauth"))

	skTok := "sk-" + "ant-" + "api03-" + strings.Repeat("Ab12_-", 4)
	bearerTok := "Bearer " + strings.Repeat("Zq91", 6)
	rawReason := fmt.Sprintf("auth fault 401 token=%s key=%s header=%s", oauth1, skTok, bearerTok)

	if err := harness.LatchFault(rtDir, "claude-code", "sonnet", credKey1, rawReason, store.Scrubber()); err != nil {
		t.Fatalf("LatchFault: %v", err)
	}

	faultPath := filepath.Join(rtDir, "faults", "claude-code.json")
	info, err := os.Lstat(faultPath)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", faultPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected fault file mode: %v", info.Mode())
	}
	rawJSON, err := os.ReadFile(faultPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", faultPath, err)
	}
	for _, leaked := range []string{oauth1, skTok, bearerTok} {
		if strings.Contains(string(rawJSON), leaked) {
			t.Fatalf("fault file leaked secret pattern in %q", string(rawJSON))
		}
	}
	if !strings.Contains(string(rawJSON), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in fault file, got %q", string(rawJSON))
	}
	var diskFault harness.Fault
	if err := json.Unmarshal(rawJSON, &diskFault); err != nil {
		t.Fatalf("unmarshal fault JSON: %v", err)
	}
	if diskFault.Harness != "claude-code" || diskFault.Model != "sonnet" || diskFault.CredKey != credKey1 {
		t.Fatalf("unexpected disk fault fields: %+v", diskFault)
	}

	gotRead, ok, err := harness.ReadFault(rtDir, "claude-code")
	if err != nil || !ok {
		t.Fatalf("ReadFault = (%+v, %v, %v), want ok=true", gotRead, ok, err)
	}
	if gotRead.Harness != "claude-code" || gotRead.Model != "sonnet" || gotRead.CredKey != credKey1 || gotRead.Reason == "" {
		t.Fatalf("ReadFault fields mismatch: %+v", gotRead)
	}

	gotActive, ok, err := harness.ActiveFault(rtDir, "claude-code", "sonnet", credKey1)
	if err != nil || !ok {
		t.Fatalf("ActiveFault exact match = (%+v, %v, %v), want ok=true", gotActive, ok, err)
	}

	// Secret rotation produces a new credKey so the latched fault no longer matches.
	oauth2 := "oauth-secret-two-" + strings.Repeat("B2", 10)
	if err := store.Set(ctx, "claude-oauth", []byte(oauth2)); err != nil {
		t.Fatalf("store.Set(2): %v", err)
	}
	credKey2 := fmt.Sprintf("gen:%d", store.Generation("claude-oauth"))
	if credKey2 == credKey1 {
		t.Fatalf("expected credKey to change after rotation, both %q", credKey1)
	}

	nonMatching := []struct {
		name    string
		harness string
		model   string
		credKey string
	}{
		{name: "different-model", harness: "claude-code", model: "opus", credKey: credKey1},
		{name: "rotated-secret", harness: "claude-code", model: "sonnet", credKey: credKey2},
		{name: "different-harness", harness: "agy", model: "sonnet", credKey: credKey1},
	}
	for _, tc := range nonMatching {
		t.Run(tc.name, func(t *testing.T) {
			f, matched, err := harness.ActiveFault(rtDir, tc.harness, tc.model, tc.credKey)
			if err != nil || matched {
				t.Fatalf("ActiveFault(%s) = (%+v, %v, %v), want (zero, false, nil)", tc.name, f, matched, err)
			}
		})
	}

	if err := harness.ClearFault(rtDir, "claude-code"); err != nil {
		t.Fatalf("ClearFault: %v", err)
	}
	if _, err := os.Lstat(faultPath); !os.IsNotExist(err) {
		t.Fatalf("expected fault file removed after ClearFault, stat err=%v", err)
	}
	if _, ok, err := harness.ReadFault(rtDir, "claude-code"); err != nil || ok {
		t.Fatalf("ReadFault after ClearFault = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := harness.ActiveFault(rtDir, "claude-code", "sonnet", credKey1); err != nil || ok {
		t.Fatalf("ActiveFault after ClearFault = (%v, %v), want (false, nil)", ok, err)
	}
	if err := harness.ClearFault(rtDir, "claude-code"); err != nil {
		t.Fatalf("ClearFault idempotent call: %v", err)
	}
}

func TestFaultRefusesSymlinks(t *testing.T) {
	t.Run("symlink-faults-dir", func(t *testing.T) {
		base := t.TempDir()
		rtDir := filepath.Join(base, "rt")
		if err := os.MkdirAll(rtDir, 0o700); err != nil {
			t.Fatalf("mkdir rtDir: %v", err)
		}
		targetDir := filepath.Join(base, "elsewhere")
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatalf("mkdir targetDir: %v", err)
		}
		if err := os.Symlink(targetDir, filepath.Join(rtDir, "faults")); err != nil {
			t.Fatalf("symlink faults dir: %v", err)
		}

		if err := harness.LatchFault(rtDir, "claude-code", "sonnet", "gen:1", "err", nil); err == nil {
			t.Fatal("LatchFault succeeded through symlinked faults dir")
		}
		if _, _, err := harness.ReadFault(rtDir, "claude-code"); err == nil {
			t.Fatal("ReadFault succeeded through symlinked faults dir")
		}
		if _, _, err := harness.ActiveFault(rtDir, "claude-code", "sonnet", "gen:1"); err == nil {
			t.Fatal("ActiveFault succeeded through symlinked faults dir")
		}
		if err := harness.ClearFault(rtDir, "claude-code"); err == nil {
			t.Fatal("ClearFault succeeded through symlinked faults dir")
		}
	})

	t.Run("symlink-fault-file", func(t *testing.T) {
		base := t.TempDir()
		rtDir := filepath.Join(base, "rt")
		faultsDir := filepath.Join(rtDir, "faults")
		if err := os.MkdirAll(faultsDir, 0o700); err != nil {
			t.Fatalf("mkdir faultsDir: %v", err)
		}
		victim := filepath.Join(base, "victim.json")
		const orig = `{"harness":"claude-code","model":"sonnet","cred_key":"gen:1","reason":"keep"}`
		if err := os.WriteFile(victim, []byte(orig), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		if err := os.Symlink(victim, filepath.Join(faultsDir, "claude-code.json")); err != nil {
			t.Fatalf("symlink fault file: %v", err)
		}

		if err := harness.LatchFault(rtDir, "claude-code", "sonnet", "gen:1", "overwrite", nil); err == nil {
			t.Fatal("LatchFault succeeded through symlinked fault file")
		}
		if _, _, err := harness.ReadFault(rtDir, "claude-code"); err == nil {
			t.Fatal("ReadFault succeeded through symlinked fault file")
		}
		if _, _, err := harness.ActiveFault(rtDir, "claude-code", "sonnet", "gen:1"); err == nil {
			t.Fatal("ActiveFault succeeded through symlinked fault file")
		}
		if err := harness.ClearFault(rtDir, "claude-code"); err == nil {
			t.Fatal("ClearFault succeeded through symlinked fault file")
		}
		gotVictim, err := os.ReadFile(victim)
		if err != nil || string(gotVictim) != orig {
			t.Fatalf("victim modified via symlink: got=%q err=%v", string(gotVictim), err)
		}
	})

	t.Run("symlink-runtime-dir", func(t *testing.T) {
		base := t.TempDir()
		realRT := filepath.Join(base, "real-rt")
		if err := os.MkdirAll(realRT, 0o700); err != nil {
			t.Fatalf("mkdir realRT: %v", err)
		}
		symRT := filepath.Join(base, "sym-rt")
		if err := os.Symlink(realRT, symRT); err != nil {
			t.Fatalf("symlink runtime_dir: %v", err)
		}

		if err := harness.LatchFault(symRT, "claude-code", "sonnet", "gen:1", "err", nil); err == nil {
			t.Fatal("LatchFault succeeded through symlinked runtime_dir")
		}
		if _, _, err := harness.ReadFault(symRT, "claude-code"); err == nil {
			t.Fatal("ReadFault succeeded through symlinked runtime_dir")
		}
	})
}

func TestFaultInvalidInputs(t *testing.T) {
	rtDir := t.TempDir()
	for _, badHarness := range []string{"", "../escape", "a/b", ".hidden"} {
		if err := harness.LatchFault(rtDir, badHarness, "sonnet", "gen:1", "err", nil); err == nil {
			t.Fatalf("LatchFault(%q) expected error", badHarness)
		}
		if _, _, err := harness.ReadFault(rtDir, badHarness); err == nil {
			t.Fatalf("ReadFault(%q) expected error", badHarness)
		}
		if _, _, err := harness.ActiveFault(rtDir, badHarness, "sonnet", "gen:1"); err == nil {
			t.Fatalf("ActiveFault(%q) expected error", badHarness)
		}
		if err := harness.ClearFault(rtDir, badHarness); err == nil {
			t.Fatalf("ClearFault(%q) expected error", badHarness)
		}
	}
	if err := harness.LatchFault("", "claude-code", "sonnet", "gen:1", "err", nil); err == nil {
		t.Fatal("LatchFault with empty runtimeDir expected error")
	}
}

func assertCredKeySafe(t *testing.T, credKey string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(credKey, sec) {
			t.Fatal("CredKey leaked raw secret")
		}
		sum := sha256.Sum256([]byte(sec))
		digest := hex.EncodeToString(sum[:])
		if strings.Contains(credKey, digest[:16]) {
			t.Fatal("CredKey leaked raw secret digest")
		}
	}
}

func TestCredKeyCrossProcessAndRotation(t *testing.T) {
	ctx := context.Background()
	sec1 := "cross-process-oauth-secret-one-len35"
	sec2 := "cross-process-oauth-secret-two-len35"

	t.Run("vps-file-cross-process-and-rotation", func(t *testing.T) {
		tokPath := filepath.Join(t.TempDir(), "oauth.tok")
		if err := os.WriteFile(tokPath, []byte(sec1+"\n"), 0o600); err != nil {
			t.Fatalf("write tokPath: %v", err)
		}
		vpsCfg := model.VPSConfig{Files: map[string]string{"claude-oauth": tokPath}}

		s1 := secret.NewVPSStore(vpsCfg, io.Discard)
		k1 := harness.CredKey("claude-oauth", s1)
		if k1 == "" {
			t.Fatal("expected non-empty CredKey for present vps_file secret")
		}
		assertCredKeySafe(t, k1, sec1)

		s2 := secret.NewVPSStore(vpsCfg, io.Discard)
		k2 := harness.CredKey("claude-oauth", s2)
		if k2 != k1 {
			t.Fatalf("fresh VPSStore CredKey = %q, want %q", k2, k1)
		}

		if err := os.WriteFile(tokPath, []byte(sec2+"\n"), 0o600); err != nil {
			t.Fatalf("rotate tokPath: %v", err)
		}
		future := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(tokPath, future, future); err != nil {
			t.Fatalf("chtimes tokPath: %v", err)
		}
		s3 := secret.NewVPSStore(vpsCfg, io.Discard)
		k3 := harness.CredKey("claude-oauth", s3)
		if k3 == "" || k3 == k1 {
			t.Fatalf("expected rotated vps_file CredKey to differ from %q, got %q", k1, k3)
		}
		assertCredKeySafe(t, k3, sec2)
	})

	if runtime.GOOS == "linux" && secret.IsTmpfs("/dev/shm") {
		t.Run("tmpfs-cross-process-and-rotation", func(t *testing.T) {
			shmDir, err := os.MkdirTemp("/dev/shm", "auto-review-credkey-*")
			if err != nil {
				t.Fatalf("MkdirTemp /dev/shm: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(shmDir) })
			rtDir := filepath.Join(shmDir, "rt")

			s1, err := secret.NewTmpfsStore(rtDir)
			if err != nil {
				t.Fatalf("NewTmpfsStore(1): %v", err)
			}
			if err := s1.Set(ctx, "claude-oauth", []byte(sec1)); err != nil {
				t.Fatalf("s1.Set(1): %v", err)
			}
			if s1.Generation("claude-oauth") < 1 {
				t.Fatalf("expected Generation >= 1, got %d", s1.Generation("claude-oauth"))
			}
			k1 := harness.CredKey("claude-oauth", s1)
			if k1 == "" {
				t.Fatal("expected non-empty CredKey for tmpfs secret")
			}
			assertCredKeySafe(t, k1, sec1)

			// Fresh TmpfsStore simulates a new CLI process (Generation == 0 in memory).
			s2, err := secret.NewTmpfsStore(rtDir)
			if err != nil {
				t.Fatalf("NewTmpfsStore(2): %v", err)
			}
			k2 := harness.CredKey("claude-oauth", s2)
			if k2 != k1 {
				t.Fatalf("fresh TmpfsStore CredKey = %q, want %q", k2, k1)
			}

			if err := s1.Set(ctx, "claude-oauth", []byte(sec2)); err != nil {
				t.Fatalf("s1.Set(2): %v", err)
			}
			s3, err := secret.NewTmpfsStore(rtDir)
			if err != nil {
				t.Fatalf("NewTmpfsStore(3): %v", err)
			}
			k3 := harness.CredKey("claude-oauth", s3)
			if k3 == "" || k3 == k1 {
				t.Fatalf("expected rotated tmpfs CredKey to differ from %q, got %q", k1, k3)
			}
			assertCredKeySafe(t, k3, sec2)
		})
	}
}

func TestValidateModelSyntax(t *testing.T) {
	if harness.MaxModelIDLength != 128 {
		t.Fatalf("MaxModelIDLength = %d, want 128", harness.MaxModelIDLength)
	}
	valid := []string{
		"helium",
		"claude-sonnet-5-5-medium",
		"gemini-4-hydrogen:high",
		strings.Repeat("a", harness.MaxModelIDLength),
	}
	for _, raw := range valid {
		if err := harness.ValidateModelSyntax(raw); err != nil {
			t.Fatalf("ValidateModelSyntax(%q) unexpected error: %v", raw, err)
		}
	}
	invalid := []string{
		"",
		strings.Repeat("a", harness.MaxModelIDLength+1),
		"--bad-flag",
		"-m",
		"model name",
		"model\tname",
		" helium",
		"helium ",
		"model\x00name",
		"model\nname",
		"model\x7fname",
	}
	for _, raw := range invalid {
		if err := harness.ValidateModelSyntax(raw); err == nil {
			t.Fatalf("ValidateModelSyntax(%q) expected error", raw)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	cases := []struct {
		msg  string
		want time.Duration
	}{
		{"quota exceeded. Resets in 2h 30m", 2*time.Hour + 30*time.Minute},
		{"Resets in 45m", 45 * time.Minute},
		{"Resets in 1h5m10s", time.Hour + 5*time.Minute + 10*time.Second},
		{"Resets in 30 seconds", 30 * time.Second},
		{"HTTP 429; Retry-After: 120", 120 * time.Second},
		{"no retry hint in message", 0},
		{"", 0},
	}
	for _, tc := range cases {
		if got := harness.ParseRetryAfter(tc.msg); got != tc.want {
			t.Fatalf("ParseRetryAfter(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}
}

func TestModelFaultLifecycleScrubbingAndSymlinks(t *testing.T) {
	rtDir := filepath.Join(t.TempDir(), "runtime")
	store := secret.NewMemoryStore()
	oauthSec := "model-fault-oauth-" + strings.Repeat("Q2", 8)
	if err := store.Set(context.Background(), "agy-oauth", []byte(oauthSec)); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	sc := store.Scrubber()

	if err := harness.LatchFault(rtDir, "agy", "auto", "gen:1", "auth 401", sc); err != nil {
		t.Fatalf("LatchFault: %v", err)
	}
	if err := harness.LatchModelFault(rtDir, "agy", "helium", "404 model not found token="+oauthSec, sc); err != nil {
		t.Fatalf("LatchModelFault: %v", err)
	}

	faultsDir := filepath.Join(rtDir, "faults")
	entries, err := os.ReadDir(faultsDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", faultsDir, err)
	}
	foundModelFile := false
	for _, e := range entries {
		if e.Name() == "agy.json" {
			continue
		}
		foundModelFile = true
		p := filepath.Join(faultsDir, e.Name())
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", p, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("unexpected model fault file mode for %s: %v", e.Name(), info.Mode())
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", p, err)
		}
		if strings.Contains(string(raw), oauthSec) {
			t.Fatalf("model fault file leaked secret: %s", raw)
		}
		if !strings.Contains(string(raw), "[REDACTED]") {
			t.Fatalf("model fault file missing [REDACTED]: %s", raw)
		}
	}
	if !foundModelFile {
		t.Fatalf("expected model fault file in %s, entries=%v", faultsDir, entries)
	}

	if f, ok, err := harness.ActiveModelFault(rtDir, "agy", "helium"); err != nil || !ok {
		t.Fatalf("ActiveModelFault(agy, helium) = (%+v, %v, %v), want ok=true", f, ok, err)
	}
	if f, ok, err := harness.ActiveModelFault(rtDir, "agy", "flash"); err != nil || ok {
		t.Fatalf("ActiveModelFault(agy, flash) = (%+v, %v, %v), want ok=false", f, ok, err)
	}
	if f, ok, err := harness.ActiveModelFault(rtDir, "claude-code", "helium"); err != nil || ok {
		t.Fatalf("ActiveModelFault(claude-code, helium) = (%+v, %v, %v), want ok=false", f, ok, err)
	}

	if err := harness.ClearModelFaults(rtDir); err != nil {
		t.Fatalf("ClearModelFaults: %v", err)
	}
	if _, ok, err := harness.ActiveModelFault(rtDir, "agy", "helium"); err != nil || ok {
		t.Fatalf("ActiveModelFault after ClearModelFaults = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := harness.ActiveFault(rtDir, "agy", "auto", "gen:1"); err != nil || !ok {
		t.Fatalf("auth fault should remain after ClearModelFaults: ok=%v err=%v", ok, err)
	}

	t.Run("refuses-symlinked-faults-dir", func(t *testing.T) {
		base := t.TempDir()
		symRT := filepath.Join(base, "rt")
		if err := os.MkdirAll(symRT, 0o700); err != nil {
			t.Fatalf("mkdir symRT: %v", err)
		}
		target := filepath.Join(base, "elsewhere")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatalf("mkdir target: %v", err)
		}
		if err := os.Symlink(target, filepath.Join(symRT, "faults")); err != nil {
			t.Fatalf("symlink faults: %v", err)
		}
		if err := harness.LatchModelFault(symRT, "agy", "helium", "404", nil); err == nil {
			t.Fatal("LatchModelFault succeeded through symlinked faults dir")
		}
		if _, _, err := harness.ActiveModelFault(symRT, "agy", "helium"); err == nil {
			t.Fatal("ActiveModelFault succeeded through symlinked faults dir")
		}
		if err := harness.ClearModelFaults(symRT); err == nil {
			t.Fatal("ClearModelFaults succeeded through symlinked faults dir")
		}
	})
}
