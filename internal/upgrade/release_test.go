package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func standardReleasePayload(tag string, draft, prerelease bool, assets []map[string]any) map[string]any {
	if assets == nil {
		assets = []map[string]any{
			{"name": "auto-review-linux-amd64", "browser_download_url": "https://downloads.example.invalid/" + tag + "/auto-review-linux-amd64", "size": 1024},
			{"name": "auto-review-linux-arm64", "browser_download_url": "https://downloads.example.invalid/" + tag + "/auto-review-linux-arm64", "size": 1024},
			{"name": "auto-review-darwin-arm64", "browser_download_url": "https://downloads.example.invalid/" + tag + "/auto-review-darwin-arm64", "size": 1024},
			{"name": "SHA256SUMS", "browser_download_url": "https://downloads.example.invalid/" + tag + "/SHA256SUMS", "size": 256},
		}
	}
	return map[string]any{
		"tag_name":     tag,
		"draft":        draft,
		"prerelease":   prerelease,
		"published_at": time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC).Format(time.RFC3339),
		"assets":       assets,
	}
}

func TestResolveLatestAndExplicit(t *testing.T) {
	var seenPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/hanzhad/pr-auto-review/releases/latest":
			_ = json.NewEncoder(w).Encode(standardReleasePayload("v2.4.0", false, false, nil))
		case "/repos/hanzhad/pr-auto-review/releases/tags/v2.3.1":
			_ = json.NewEncoder(w).Encode(standardReleasePayload("v2.3.1", false, false, nil))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	resolver := &GitHubReleaseResolver{
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	}

	got, err := resolver.Resolve(context.Background(), ResolveRequest{
		Platform: Platform{GOOS: "linux", GOARCH: "amd64"},
	})
	if err != nil {
		t.Fatalf("Resolve latest unexpected error: %v", err)
	}
	if got.Tag != "v2.4.0" {
		t.Fatalf("Tag = %q, want v2.4.0", got.Tag)
	}
	if got.ImageTag != "2.4.0" {
		t.Fatalf("ImageTag = %q, want 2.4.0 (no leading v)", got.ImageTag)
	}
	if got.BinaryAsset.Name != "auto-review-linux-amd64" {
		t.Fatalf("BinaryAsset.Name = %q, want auto-review-linux-amd64", got.BinaryAsset.Name)
	}
	if got.ChecksumAsset.Name != "SHA256SUMS" {
		t.Fatalf("ChecksumAsset.Name = %q, want SHA256SUMS", got.ChecksumAsset.Name)
	}

	explicit, err := resolver.Resolve(context.Background(), ResolveRequest{
		TargetVersion: "v2.3.1",
		Platform:      Platform{GOOS: "darwin", GOARCH: "arm64"},
	})
	if err != nil {
		t.Fatalf("Resolve explicit unexpected error: %v", err)
	}
	if explicit.Tag != "v2.3.1" || explicit.ImageTag != "2.3.1" {
		t.Fatalf("explicit tags = (%q, %q), want (v2.3.1, 2.3.1)", explicit.Tag, explicit.ImageTag)
	}
	if explicit.BinaryAsset.Name != "auto-review-darwin-arm64" {
		t.Fatalf("BinaryAsset.Name = %q, want auto-review-darwin-arm64", explicit.BinaryAsset.Name)
	}

	if len(seenPaths) != 2 ||
		seenPaths[0] != "/repos/hanzhad/pr-auto-review/releases/latest" ||
		seenPaths[1] != "/repos/hanzhad/pr-auto-review/releases/tags/v2.3.1" {
		t.Fatalf("unexpected API paths: %v", seenPaths)
	}
}

func TestResolvePlatformMappingAndSkipBinaryAsset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(standardReleasePayload("v2.4.0", false, false, nil))
	}))
	defer srv.Close()

	resolver := &GitHubReleaseResolver{BaseURL: srv.URL, HTTPClient: srv.Client()}

	supported := []struct {
		platform Platform
		wantName string
	}{
		{Platform{GOOS: "linux", GOARCH: "amd64"}, "auto-review-linux-amd64"},
		{Platform{GOOS: "linux", GOARCH: "arm64"}, "auto-review-linux-arm64"},
		{Platform{GOOS: "darwin", GOARCH: "arm64"}, "auto-review-darwin-arm64"},
	}
	for _, tc := range supported {
		got, err := resolver.Resolve(context.Background(), ResolveRequest{Platform: tc.platform})
		if err != nil {
			t.Fatalf("Resolve(%v) unexpected error: %v", tc.platform, err)
		}
		if got.BinaryAsset.Name != tc.wantName {
			t.Fatalf("Resolve(%v) asset = %q, want %q", tc.platform, got.BinaryAsset.Name, tc.wantName)
		}
	}

	unsupported := Platform{GOOS: "darwin", GOARCH: "amd64"}
	if _, err := resolver.Resolve(context.Background(), ResolveRequest{Platform: unsupported}); !errors.Is(err, ErrUnsupportedPlatform) {
		t.Fatalf("Resolve(%v) err = %v, want ErrUnsupportedPlatform", unsupported, err)
	}

	got, err := resolver.Resolve(context.Background(), ResolveRequest{
		Platform:        unsupported,
		SkipBinaryAsset: true,
	})
	if err != nil {
		t.Fatalf("Resolve(%v, SkipBinaryAsset=true) unexpected error: %v", unsupported, err)
	}
	if got.BinaryAsset.Name != "" {
		t.Fatalf("BinaryAsset.Name = %q, want empty when SkipBinaryAsset=true", got.BinaryAsset.Name)
	}
	if got.ChecksumAsset.Name != "SHA256SUMS" {
		t.Fatalf("ChecksumAsset.Name = %q, want SHA256SUMS", got.ChecksumAsset.Name)
	}
}

func TestResolveRejectsInvalidDraftPrereleaseAndMissingAssets(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		wantErr error
	}{
		{"draft release", standardReleasePayload("v2.4.0", true, false, nil), ErrReleaseNotFound},
		{"prerelease", standardReleasePayload("v2.4.0", false, true, nil), ErrReleaseNotFound},
		{"non-strict tag", standardReleasePayload("v2.4.0-beta.1", false, false, nil), ErrInvalidVersion},
		{
			"missing binary asset",
			standardReleasePayload("v2.4.0", false, false, []map[string]any{
				{"name": "SHA256SUMS", "browser_download_url": "https://downloads.example.invalid/SHA256SUMS", "size": 256},
			}),
			ErrAssetNotFound,
		},
		{
			"missing checksum asset",
			standardReleasePayload("v2.4.0", false, false, []map[string]any{
				{"name": "auto-review-linux-amd64", "browser_download_url": "https://downloads.example.invalid/auto-review-linux-amd64", "size": 1024},
			}),
			ErrChecksumAssetNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(tc.payload)
			}))
			defer srv.Close()

			resolver := &GitHubReleaseResolver{BaseURL: srv.URL, HTTPClient: srv.Client()}
			_, err := resolver.Resolve(context.Background(), ResolveRequest{
				Platform: Platform{GOOS: "linux", GOARCH: "amd64"},
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Resolve() err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestResolveNotFoundRateLimitAndTokenScrubbing(t *testing.T) {
	t.Run("404 release not found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()

		resolver := &GitHubReleaseResolver{BaseURL: srv.URL, HTTPClient: srv.Client()}
		_, err := resolver.Resolve(context.Background(), ResolveRequest{
			TargetVersion: "v9.9.9",
			Platform:      Platform{GOOS: "linux", GOARCH: "amd64"},
		})
		if !errors.Is(err, ErrReleaseNotFound) {
			t.Fatalf("err = %v, want ErrReleaseNotFound", err)
		}
	})

	t.Run("403 rate limited", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "1700000000")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		}))
		defer srv.Close()

		resolver := &GitHubReleaseResolver{BaseURL: srv.URL, HTTPClient: srv.Client()}
		_, err := resolver.Resolve(context.Background(), ResolveRequest{
			Platform: Platform{GOOS: "linux", GOARCH: "amd64"},
		})
		if !errors.Is(err, ErrRateLimited) {
			t.Fatalf("err = %v, want ErrRateLimited", err)
		}
	})

	t.Run("429 rate limited", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		resolver := &GitHubReleaseResolver{BaseURL: srv.URL, HTTPClient: srv.Client()}
		_, err := resolver.Resolve(context.Background(), ResolveRequest{
			Platform: Platform{GOOS: "linux", GOARCH: "amd64"},
		})
		if !errors.Is(err, ErrRateLimited) {
			t.Fatalf("err = %v, want ErrRateLimited", err)
		}
	})

	t.Run("token scrubbed from errors", func(t *testing.T) {
		fakeTok := "gh" + "p_" + "SyntheticSecretTokenForTest123456"
		sc := secret.NewScrubber()
		sc.Add([]byte(fakeTok))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("echoed auth: " + r.Header.Get("Authorization")))
		}))
		defer srv.Close()

		resolver := &GitHubReleaseResolver{
			BaseURL:    srv.URL,
			HTTPClient: srv.Client(),
			Token:      fakeTok,
			Scrubber:   sc,
		}
		_, err := resolver.Resolve(context.Background(), ResolveRequest{
			Platform: Platform{GOOS: "linux", GOARCH: "amd64"},
		})
		if err == nil {
			t.Fatal("expected error for HTTP 502")
		}
		if strings.Contains(err.Error(), fakeTok) {
			t.Fatalf("error leaked raw token: %v", err)
		}
	})
}

func TestResolveRejectsHTTPSDowngradeRedirect(t *testing.T) {
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(standardReleasePayload("v2.4.0", false, false, nil))
	}))
	defer httpTarget.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpTarget.URL+r.URL.Path, http.StatusFound)
	}))
	defer tlsSrv.Close()

	resolver := &GitHubReleaseResolver{
		BaseURL:    tlsSrv.URL,
		HTTPClient: tlsSrv.Client(),
	}
	_, err := resolver.Resolve(context.Background(), ResolveRequest{
		Platform: Platform{GOOS: "linux", GOARCH: "amd64"},
	})
	if err == nil {
		t.Fatal("expected HTTPS-to-HTTP redirect to be rejected")
	}
}
