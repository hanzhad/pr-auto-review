package harness_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/harness"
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
