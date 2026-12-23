package upgrade

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"io"
	"net/http"
	"runtime"
	"strings"
	"time"
)

const releaseRepoPath = "/repos/hanzhad/pr-auto-review"

type Platform struct{ GOOS, GOARCH string }
type AssetInfo struct {
	Name        string `json:"name"`
	DownloadURL string `json:"download_url"`
	Size        int64  `json:"size"`
}
type ReleaseInfo struct {
	Tag           string    `json:"tag"`
	Version       SemVer    `json:"version"`
	ImageTag      string    `json:"image_tag"`
	PublishedAt   time.Time `json:"published_at"`
	BinaryAsset   AssetInfo `json:"binary_asset"`
	ChecksumAsset AssetInfo `json:"checksum_asset"`
}
type ResolveRequest struct {
	TargetVersion   string
	Platform        Platform
	SkipBinaryAsset bool
}
type ReleaseResolver interface {
	Resolve(ctx context.Context, req ResolveRequest) (ReleaseInfo, error)
}
type GitHubReleaseResolver struct {
	BaseURL, Token string
	HTTPClient     *http.Client
	Scrubber       *secret.Scrubber
}

var platformAssets = map[string]string{"linux/amd64": "auto-review-linux-amd64", "linux/arm64": "auto-review-linux-arm64", "darwin/arm64": "auto-review-darwin-arm64"}

func PlatformAssetName(p Platform) (string, error) {
	if n, ok := platformAssets[p.GOOS+"/"+p.GOARCH]; ok {
		return n, nil
	}
	return "", wrapErr(ErrUnsupportedPlatform, p.GOOS+"/"+p.GOARCH+" unsupported", nil)
}
func (r *GitHubReleaseResolver) Resolve(ctx context.Context, req ResolveRequest) (ReleaseInfo, error) {
	wantAsset, path, err := "", releaseRepoPath+"/releases/latest", error(nil)
	if !req.SkipBinaryAsset {
		if wantAsset, err = PlatformAssetName(Platform{cmp.Or(req.Platform.GOOS, runtime.GOOS), cmp.Or(req.Platform.GOARCH, runtime.GOARCH)}); err != nil {
			return ReleaseInfo{}, err
		}
	}
	if req.TargetVersion != "" {
		ver, err := ParseStrictVersion(req.TargetVersion)
		if err != nil {
			return ReleaseInfo{}, err
		}
		path = releaseRepoPath + "/releases/tags/" + ver.Tag()
	}
	resp, err := doHTTPGet(ctx, r.HTTPClient, r.Scrubber, strings.TrimRight(cmp.Or(r.BaseURL, "https://api.github.com"), "/")+path, r.Token)
	if err != nil {
		return ReleaseInfo{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ReleaseInfo{}, wrapErr(ErrReleaseNotFound, "release not found", nil)
	case resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0"):
		return ReleaseInfo{}, wrapErr(ErrRateLimited, "GitHub API rate limit exceeded; set GITHUB_TOKEN", nil)
	case resp.StatusCode != http.StatusOK:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return ReleaseInfo{}, wrapErr(ErrNetwork, scrubWith(r.Scrubber, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))), nil)
	}
	var p struct {
		TagName     string    `json:"tag_name"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
		PublishedAt time.Time `json:"published_at"`
		Assets      []struct {
			Name               string
			BrowserDownloadURL string `json:"browser_download_url"`
			Size               int64
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&p); err != nil {
		return ReleaseInfo{}, wrapErr(ErrNetwork, "decode release JSON failed", err)
	}
	if p.Draft || p.Prerelease {
		return ReleaseInfo{}, wrapErr(ErrReleaseNotFound, "draft or prerelease rejected", nil)
	}
	ver, err := ParseStrictVersion(p.TagName)
	if err != nil {
		return ReleaseInfo{}, err
	}
	info := ReleaseInfo{Tag: ver.Tag(), Version: ver, ImageTag: ver.Canonical(), PublishedAt: p.PublishedAt}
	for _, a := range p.Assets {
		if a.Name != "SHA256SUMS" && (wantAsset == "" || a.Name != wantAsset) {
			continue
		}
		if !strings.HasPrefix(a.BrowserDownloadURL, "https://") {
			return ReleaseInfo{}, wrapErr(ErrNetwork, "refusing non-HTTPS URL", nil)
		}
		if ai := (AssetInfo{a.Name, a.BrowserDownloadURL, a.Size}); a.Name == "SHA256SUMS" {
			info.ChecksumAsset = ai
		} else {
			info.BinaryAsset = ai
		}
	}
	switch {
	case info.ChecksumAsset.Name == "":
		return ReleaseInfo{}, wrapErr(ErrChecksumAssetNotFound, "missing SHA256SUMS asset", nil)
	case !req.SkipBinaryAsset && info.BinaryAsset.Name == "":
		return ReleaseInfo{}, wrapErr(ErrAssetNotFound, "missing asset "+wantAsset, nil)
	}
	return info, nil
}
func scrubWith(sc *secret.Scrubber, s string) string {
	if sc == nil {
		sc = secret.NewScrubber()
	}
	return sc.Scrub(s)
}
func doHTTPGet(ctx context.Context, base *http.Client, sc *secret.Scrubber, url, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, wrapErr(ErrNetwork, scrubWith(sc, err.Error()), err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "pr-auto-review-upgrade")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c := http.Client{Timeout: 60 * time.Second}
	if base != nil {
		c = *base
	}
	prev := c.CheckRedirect
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 || (len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && r.URL.Scheme != "https") {
			return wrapErr(ErrNetwork, "refused unsafe redirect", nil)
		}
		if prev != nil {
			return prev(r, via)
		}
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, wrapErr(ErrNetwork, scrubWith(sc, err.Error()), err)
	}
	return resp, nil
}
