package daemon_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func TestEvaluateHealthReportsRouteCooldownAndAuthFault(t *testing.T) {
	ctx := context.Background()
	rtDir := filepath.Join(t.TempDir(), "rt")
	st := secret.NewMemoryStore()
	if err := st.Set(ctx, "agy-tok-1", []byte("agy-secret-one-123456")); err != nil {
		t.Fatalf("store.Set(agy-tok-1): %v", err)
	}
	if err := st.Set(ctx, "agy-tok-2", []byte("agy-secret-two-123456")); err != nil {
		t.Fatalf("store.Set(agy-tok-2): %v", err)
	}

	// Verify JSON field names on HarnessHealth.
	sample := daemon.HarnessHealth{
		Profile:       "agy_primary",
		Kind:          "agy",
		Model:         "sonnet",
		Cooldown:      true,
		CooldownUntil: "2026-04-02T12:15:00Z",
	}
	raw, err := json.Marshal(sample)
	if err != nil {
		t.Fatalf("json.Marshal(HarnessHealth): %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded["cooldown"] != true || decoded["cooldown_until"] != "2026-04-02T12:15:00Z" {
		t.Fatalf("unexpected HarnessHealth JSON tags: %s", string(raw))
	}

	until := time.Now().UTC().Add(15 * time.Minute).Truncate(time.Second)
	if err := harness.LatchCooldown(rtDir, "agy", "agy_primary", "sonnet", until, "quota hit", st.Scrubber()); err != nil {
		t.Fatalf("LatchCooldown: %v", err)
	}
	credKey2 := harness.CredKey("agy-tok-2", st)
	if err := harness.LatchAuthFault(rtDir, "agy_secondary", "agy", credKey2, "auth failed", st.Scrubber()); err != nil {
		t.Fatalf("LatchAuthFault: %v", err)
	}

	cfg := model.Config{
		Version: 2,
		Auth: map[string]model.AuthProfile{
			"app":           {Kind: "github-app", AppID: 1, InstallationID: 2, PrivateKeySecret: "app-key"},
			"agy_primary":   {Kind: "agy", TokenSecret: "agy-tok-1"},
			"agy_secondary": {Kind: "agy", TokenSecret: "agy-tok-2"},
		},
		Defaults: model.DefaultsConfig{
			Forge:     "github",
			ForgeAuth: "app",
			Tracker:   "github-issues",
			Routes: []model.RouteConfig{
				{Harness: "agy", HarnessAuth: "agy_primary", Model: "sonnet"},
				{Harness: "agy", HarnessAuth: "agy_secondary", Model: "flash"},
			},
		},
	}

	payload, err := daemon.EvaluateHealth(ctx, cfg, "ram", rtDir, st, func(context.Context, model.Config, model.RepoConfig) (forge.Forge, error) {
		return newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true}), nil
	})
	if err != nil {
		t.Fatalf("EvaluateHealth: %v", err)
	}

	var sawCooldown, sawFault bool
	for _, hh := range payload.Harnesses {
		if hh.Profile == "agy_primary" && hh.Model == "sonnet" {
			sawCooldown = true
			if !hh.Cooldown || hh.CooldownUntil == "" {
				t.Fatalf("expected cooldown=true and non-empty cooldown_until for agy_primary/sonnet, got %+v", hh)
			}
		}
		if hh.Profile == "agy_secondary" {
			sawFault = true
			if !hh.Faulted || hh.FaultKind != harness.FaultKindAuth {
				t.Fatalf("expected faulted=true and fault_kind=%q for agy_secondary, got %+v", harness.FaultKindAuth, hh)
			}
		}
	}
	if !sawCooldown {
		t.Fatalf("missing HarnessHealth entry for agy_primary/sonnet in %+v", payload.Harnesses)
	}
	if !sawFault {
		t.Fatalf("missing HarnessHealth entry for agy_secondary in %+v", payload.Harnesses)
	}
}
