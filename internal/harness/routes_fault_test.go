package harness_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func TestDefaultQuotaCooldown(t *testing.T) {
	if harness.DefaultQuotaCooldown != 15*time.Minute {
		t.Fatalf("DefaultQuotaCooldown = %v, want %v", harness.DefaultQuotaCooldown, 15*time.Minute)
	}
}

func TestScopedAuthFaultLifecycleAndScrubbing(t *testing.T) {
	ctx := context.Background()
	rtDir := filepath.Join(t.TempDir(), "runtime")

	store := secret.NewMemoryStore()
	secretVal := "agy-secret-token-" + strings.Repeat("K7", 10)
	if err := store.Set(ctx, "agy-tok-1", []byte(secretVal)); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	credKey1 := harness.CredKey("agy-tok-1", store)

	rawReason := "401 unauthorized token=" + secretVal
	if err := harness.LatchAuthFault(rtDir, "agy_primary", "agy", credKey1, rawReason, store.Scrubber()); err != nil {
		t.Fatalf("LatchAuthFault: %v", err)
	}

	// Verify 0600 regular non-symlink file in faults directory and no secret leakage.
	faultsDir := filepath.Join(rtDir, "faults")
	entries, err := os.ReadDir(faultsDir)
	if err != nil {
		t.Fatalf("ReadDir(faults): %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected at least one fault file written")
	}
	for _, entry := range entries {
		p := filepath.Join(faultsDir, entry.Name())
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", p, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("unexpected fault file mode for %s: %v", entry.Name(), info.Mode())
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", p, err)
		}
		if strings.Contains(string(data), secretVal) {
			t.Fatalf("fault file %s leaked secret value", entry.Name())
		}
		if !strings.Contains(string(data), "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in fault file %s, got %q", entry.Name(), string(data))
		}
	}

	// Matches regardless of model because auth faults are scoped to harness_auth.
	got, ok, err := harness.ActiveAuthFault(rtDir, "agy_primary", "agy", credKey1)
	if err != nil || !ok {
		t.Fatalf("ActiveAuthFault(agy_primary) = (%+v, %v, %v), want ok=true", got, ok, err)
	}
	if got.Kind != harness.FaultKindAuth || got.Harness != "agy_primary" && got.Harness != "agy" {
		t.Fatalf("unexpected Fault fields: %+v", got)
	}
	if strings.Contains(got.Reason, secretVal) {
		t.Fatalf("Fault.Reason leaked secret: %q", got.Reason)
	}

	// Does not affect another harness_auth profile.
	if f, active, err := harness.ActiveAuthFault(rtDir, "agy_secondary", "agy", credKey1); err != nil || active {
		t.Fatalf("ActiveAuthFault(agy_secondary) = (%+v, %v, %v), want inactive", f, active, err)
	}

	// Clears when credKey changes (secret rotation).
	if err := store.Set(ctx, "agy-tok-1", []byte("agy-secret-rotated-"+strings.Repeat("M8", 10))); err != nil {
		t.Fatalf("store.Set(rotate): %v", err)
	}
	credKey2 := harness.CredKey("agy-tok-1", store)
	if credKey2 == credKey1 {
		t.Fatalf("expected credKey to change after rotation, both %q", credKey1)
	}
	if f, active, err := harness.ActiveAuthFault(rtDir, "agy_primary", "agy", credKey2); err != nil || active {
		t.Fatalf("ActiveAuthFault(rotated credKey) = (%+v, %v, %v), want inactive", f, active, err)
	}
}

func TestScopedCooldownLifecycleAndExpiry(t *testing.T) {
	rtDir := filepath.Join(t.TempDir(), "runtime")
	sc := secret.NewScrubber()
	tok := "quota-secret-tok-" + strings.Repeat("Q9", 8)
	sc.Add([]byte(tok))

	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	until := now.Add(10 * time.Minute)
	reason := "quota exceeded for token=" + tok

	if err := harness.LatchCooldown(rtDir, "agy", "agy_primary", "sonnet", until, reason, sc); err != nil {
		t.Fatalf("LatchCooldown: %v", err)
	}

	// Active before Until.
	cd, ok, err := harness.ActiveCooldown(rtDir, "agy_primary", "agy", "sonnet", until.Add(-time.Second))
	if err != nil || !ok {
		t.Fatalf("ActiveCooldown(before until) = (%+v, %v, %v), want ok=true", cd, ok, err)
	}
	wantCheck := harness.Cooldown{
		Harness:     "agy",
		HarnessAuth: "agy_primary",
		Model:       "sonnet",
	}
	if cd.Harness != wantCheck.Harness || cd.HarnessAuth != wantCheck.HarnessAuth || cd.Model != wantCheck.Model {
		t.Fatalf("unexpected Cooldown identity: %+v", cd)
	}
	if !cd.Until.Equal(until) {
		t.Fatalf("Cooldown.Until = %v, want %v", cd.Until, until)
	}
	if strings.Contains(cd.Reason, tok) {
		t.Fatalf("Cooldown.Reason leaked secret: %q", cd.Reason)
	}

	// Does not affect another model on the same harness_auth.
	if got, active, err := harness.ActiveCooldown(rtDir, "agy_primary", "agy", "flash", now); err != nil || active {
		t.Fatalf("ActiveCooldown(other model) = (%+v, %v, %v), want inactive", got, active, err)
	}

	// Does not affect the same model on another harness_auth.
	if got, active, err := harness.ActiveCooldown(rtDir, "agy_secondary", "agy", "sonnet", now); err != nil || active {
		t.Fatalf("ActiveCooldown(other auth) = (%+v, %v, %v), want inactive", got, active, err)
	}

	// Active iff now.Before(Until).
	if got, active, err := harness.ActiveCooldown(rtDir, "agy_primary", "agy", "sonnet", until); err != nil || active {
		t.Fatalf("ActiveCooldown(at until) = (%+v, %v, %v), want inactive", got, active, err)
	}
	if got, active, err := harness.ActiveCooldown(rtDir, "agy_primary", "agy", "sonnet", until.Add(time.Second)); err != nil || active {
		t.Fatalf("ActiveCooldown(after until) = (%+v, %v, %v), want inactive", got, active, err)
	}
}
