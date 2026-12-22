package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/model"
)

func writeRoutesConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestRouteConfigEffectiveModel(t *testing.T) {
	cases := []struct {
		name  string
		route model.RouteConfig
		want  string
	}{
		{
			name:  "appends_effort_when_no_colon",
			route: model.RouteConfig{Harness: "agy", Model: "sonnet", Effort: "high"},
			want:  "sonnet:high",
		},
		{
			name:  "returns_model_when_effort_empty",
			route: model.RouteConfig{Harness: "claude-code", Model: "sonnet"},
			want:  "sonnet",
		},
		{
			name:  "keeps_model_when_already_has_colon",
			route: model.RouteConfig{Harness: "agy", Model: "flash:low", Effort: "high"},
			want:  "flash:low",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.route.EffectiveModel(); got != tc.want {
				t.Fatalf("EffectiveModel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEffectiveRoutesResolution(t *testing.T) {
	t.Run("legacy_defaults_resolves_to_single_route", func(t *testing.T) {
		path := writeRoutesConfig(t, `version: 2
auth:
  app:
    kind: github-app
    app_id: 1
    installation_id: 2
    private_key_secret: app-key
  cc_primary:
    kind: claude-code
    token_secret: cc-tok
defaults:
  forge: github
  forge_auth: app
  tracker: github-issues
  harness: claude-code
  harness_auth: cc_primary
  model: sonnet
repos:
  - repo: acme/api
`)
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		got := config.EffectiveRoutes(cfg, cfg.Repos[0])
		if len(got) != 1 {
			t.Fatalf("len(EffectiveRoutes) = %d, want 1 (%+v)", len(got), got)
		}
		want := model.RouteConfig{Harness: "claude-code", HarnessAuth: "cc_primary", Model: "sonnet"}
		if got[0] != want {
			t.Fatalf("got[0] = %+v, want %+v", got[0], want)
		}
	})

	t.Run("defaults_routes_preserves_order_and_effort", func(t *testing.T) {
		path := writeRoutesConfig(t, `version: 2
auth:
  app:
    kind: github-app
    app_id: 1
    installation_id: 2
    private_key_secret: app-key
  agy_primary:
    kind: agy
    token_secret: agy-tok-1
  agy_secondary:
    kind: agy
    token_secret: agy-tok-2
  cc_primary:
    kind: claude-code
    token_secret: cc-tok
defaults:
  forge: github
  forge_auth: app
  tracker: github-issues
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: sonnet
      effort: high
    - harness: agy
      harness_auth: agy_secondary
      model: flash
    - harness: claude-code
      harness_auth: cc_primary
      model: sonnet
repos:
  - repo: acme/api
`)
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(cfg.Defaults.Routes) != 3 {
			t.Fatalf("len(Defaults.Routes) = %d, want 3", len(cfg.Defaults.Routes))
		}
		got := config.EffectiveRoutes(cfg, cfg.Repos[0])
		want := []model.RouteConfig{
			{Harness: "agy", HarnessAuth: "agy_primary", Model: "sonnet", Effort: "high"},
			{Harness: "agy", HarnessAuth: "agy_secondary", Model: "flash"},
			{Harness: "claude-code", HarnessAuth: "cc_primary", Model: "sonnet"},
		}
		if len(got) != len(want) {
			t.Fatalf("len(EffectiveRoutes) = %d, want %d", len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got[%d] = %+v, want %+v", i, got[i], want[i])
			}
		}
		if got[0].EffectiveModel() != "sonnet:high" {
			t.Fatalf("got[0].EffectiveModel() = %q, want %q", got[0].EffectiveModel(), "sonnet:high")
		}
	})

	t.Run("repo_routes_override_defaults_routes_and_legacy_defaults", func(t *testing.T) {
		path := writeRoutesConfig(t, `version: 2
auth:
  app:
    kind: github-app
    app_id: 1
    installation_id: 2
    private_key_secret: app-key
  agy_primary:
    kind: agy
    token_secret: agy-tok
  cc_primary:
    kind: claude-code
    token_secret: cc-tok
defaults:
  forge: github
  forge_auth: app
  tracker: github-issues
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: sonnet
repos:
  - repo: acme/api
    routes:
      - harness: claude-code
        harness_auth: cc_primary
        model: opus
      - harness: agy
        harness_auth: agy_primary
        model: flash
        effort: low
`)
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(cfg.Repos[0].Routes) != 2 {
			t.Fatalf("len(Repo.Routes) = %d, want 2", len(cfg.Repos[0].Routes))
		}
		got := config.EffectiveRoutes(cfg, cfg.Repos[0])
		want := []model.RouteConfig{
			{Harness: "claude-code", HarnessAuth: "cc_primary", Model: "opus"},
			{Harness: "agy", HarnessAuth: "agy_primary", Model: "flash", Effort: "low"},
		}
		if len(got) != len(want) {
			t.Fatalf("len(EffectiveRoutes) = %d, want %d", len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got[%d] = %+v, want %+v", i, got[i], want[i])
			}
		}

		legacyPath := writeRoutesConfig(t, `version: 2
auth:
  app:
    kind: github-app
    app_id: 1
    installation_id: 2
    private_key_secret: app-key
  agy_primary:
    kind: agy
    token_secret: agy-tok
  cc_primary:
    kind: claude-code
    token_secret: cc-tok
defaults:
  forge: github
  forge_auth: app
  tracker: github-issues
  harness: claude-code
  harness_auth: cc_primary
  model: sonnet
repos:
  - repo: acme/web
    routes:
      - harness: agy
        harness_auth: agy_primary
        model: flash
`)
		legacyCfg, err := config.Load(legacyPath)
		if err != nil {
			t.Fatalf("Load legacy: %v", err)
		}
		gotLegacy := config.EffectiveRoutes(legacyCfg, legacyCfg.Repos[0])
		if len(gotLegacy) != 1 || gotLegacy[0] != (model.RouteConfig{Harness: "agy", HarnessAuth: "agy_primary", Model: "flash"}) {
			t.Fatalf("gotLegacy = %+v, want single agy flash route", gotLegacy)
		}
	})
}

func TestRoutesValidationRejectsInvalidConfigs(t *testing.T) {
	baseAuth := `version: 2
auth:
  app:
    kind: github-app
    app_id: 1
    installation_id: 2
    private_key_secret: app-key
  agy_primary:
    kind: agy
    token_secret: agy-tok
  cc_primary:
    kind: claude-code
    token_secret: cc-tok
`
	cases := []struct {
		name string
		body string
	}{
		{
			name: "empty_defaults_routes",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  routes: []
`,
		},
		{
			name: "empty_repo_routes",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  harness: claude-code
  harness_auth: cc_primary
  model: sonnet
repos:
  - repo: acme/api
    routes: []
`,
		},
		{
			name: "mixed_defaults_routes_and_legacy_harness",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  harness: claude-code
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: sonnet
`,
		},
		{
			name: "mixed_defaults_routes_and_legacy_harness_auth",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  harness_auth: cc_primary
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: sonnet
`,
		},
		{
			name: "mixed_defaults_routes_and_legacy_model",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  model: sonnet
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: sonnet
`,
		},
		{
			name: "mixed_repo_routes_and_legacy_model",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: sonnet
repos:
  - repo: acme/api
    model: opus
    routes:
      - harness: claude-code
        harness_auth: cc_primary
        model: sonnet
`,
		},
		{
			name: "partial_legacy_repo_override_with_defaults_routes",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: sonnet
repos:
  - repo: acme/api
    model: flash
`,
		},
		{
			name: "unsupported_harness_in_route",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  routes:
    - harness: unknown-harness
      model: sonnet
`,
		},
		{
			name: "empty_model_in_route",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: ""
`,
		},
		{
			name: "incompatible_harness_auth_in_route",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  routes:
    - harness: agy
      harness_auth: cc_primary
      model: sonnet
`,
		},
		{
			name: "effort_on_claude_code",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  routes:
    - harness: claude-code
      harness_auth: cc_primary
      model: sonnet
      effort: high
`,
		},
		{
			name: "effort_when_model_already_has_colon",
			body: baseAuth + `defaults:
  forge: github
  forge_auth: app
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: flash:low
      effort: high
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeRoutesConfig(t, tc.body)
			if _, err := config.Load(path); !errors.Is(err, model.ErrConfigInvalid) {
				t.Fatalf("Load(%s) err = %v, want errors.Is(model.ErrConfigInvalid)", tc.name, err)
			}
		})
	}
}
