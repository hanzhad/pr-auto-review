package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/upgrade"
)

func TestDefaultReleaseResolverUsesGitHubToken(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v2.4.0",
			"assets": []map[string]any{
				{
					"name":                 "SHA256SUMS",
					"browser_download_url": "https://example.invalid/SHA256SUMS",
					"size":                 128,
				},
			},
		})
	}))
	defer srv.Close()

	res := defaultReleaseResolver(func(key string) string {
		if key == "GITHUB_TOKEN" {
			return "  test-token  "
		}
		return ""
	})
	if res.Token != "test-token" {
		t.Fatalf("Token=%q, want test-token", res.Token)
	}
	res.BaseURL = srv.URL
	if _, err := res.Resolve(context.Background(), upgrade.ResolveRequest{SkipBinaryAsset: true}); err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if gotAuth != "Bearer test-token" {
		t.Fatalf("Authorization=%q, want %q", gotAuth, "Bearer test-token")
	}
	if scrubbed := res.Scrubber.Scrub("leak test-token"); strings.Contains(scrubbed, "test-token") {
		t.Fatalf("scrubber did not redact GITHUB_TOKEN: %q", scrubbed)
	}
}

func TestDefaultAndFillUpgradeDepsReadGitHubToken(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "env-token")

	def := defaultUpgradeDeps()
	defRes, ok := def.Resolver.(*upgrade.GitHubReleaseResolver)
	if !ok || defRes.Token != "env-token" {
		t.Fatalf("defaultUpgradeDeps resolver = %#v, want Token=env-token", def.Resolver)
	}

	filled := fillUpgradeDeps(UpgradeDeps{})
	filledRes, ok := filled.Resolver.(*upgrade.GitHubReleaseResolver)
	if !ok || filledRes.Token != "env-token" {
		t.Fatalf("fillUpgradeDeps resolver = %#v, want Token=env-token", filled.Resolver)
	}

	if scrubbed := scrubUpgradeError("failed with env-token"); strings.Contains(scrubbed, "env-token") {
		t.Fatalf("scrubUpgradeError leaked GITHUB_TOKEN: %q", scrubbed)
	}
}
