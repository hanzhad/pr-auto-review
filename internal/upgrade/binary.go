package upgrade

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

type BinaryUpdateRequest struct {
	Release                        ReleaseInfo
	CurrentVersion, TargetPath     string
	Force, ExplicitVersion, DryRun bool
}
type BinaryUpdateResult struct {
	Action      VersionAction `json:"action"`
	Updated     bool          `json:"updated"`
	TargetPath  string        `json:"target_path"`
	FromVersion string        `json:"from_version"`
	ToVersion   string        `json:"to_version"`
	SHA256      string        `json:"sha256,omitempty"`
}
type BinaryUpdater interface {
	Update(ctx context.Context, req BinaryUpdateRequest) (BinaryUpdateResult, error)
}
type AtomicBinaryUpdater struct {
	HTTPClient *http.Client
	Checksum   ChecksumVerifier
	Scrubber   *secret.Scrubber
}

func (u *AtomicBinaryUpdater) Update(ctx context.Context, req BinaryUpdateRequest) (BinaryUpdateResult, error) {
	target, err := req.TargetPath, error(nil)
	if target == "" {
		if target, err = os.Executable(); err != nil {
			return BinaryUpdateResult{}, err
		}
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return BinaryUpdateResult{}, err
	}
	dec := EvaluateVersion(req.CurrentVersion, req.Release.Version, req.Force, req.ExplicitVersion)
	res := BinaryUpdateResult{dec.Action, false, resolved, req.CurrentVersion, req.Release.Tag, ""}
	if dec.Action == ActionUpToDate || req.DryRun {
		return res, nil
	}
	if !strings.HasPrefix(req.Release.ChecksumAsset.DownloadURL, "https://") || !strings.HasPrefix(req.Release.BinaryAsset.DownloadURL, "https://") {
		return res, wrapErr(ErrNetwork, "refusing non-HTTPS URL", nil)
	}
	expectedHash, err := u.fetchExpectedHash(ctx, req.Release)
	if err != nil {
		return res, err
	}
	mode, dir := os.FileMode(0o755), filepath.Dir(resolved)
	if info, err := os.Stat(resolved); err == nil {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(dir, ".auto-review-upgrade-*.tmp")
	if err != nil {
		return res, mapFSError(err, dir)
	}
	tmpPath, renamed := tmp.Name(), false
	defer func() {
		if !renamed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	actualHash, err := u.downloadAndHash(ctx, req.Release.BinaryAsset, tmp)
	if err != nil {
		return res, err
	}
	if subtle.ConstantTimeCompare([]byte(actualHash), []byte(expectedHash)) != 1 {
		return res, wrapErr(ErrChecksumMismatch, fmt.Sprintf("expected %s, got %s", expectedHash, actualHash), nil)
	}
	for _, fn := range []func() error{func() error { return tmp.Chmod(mode) }, tmp.Sync, tmp.Close} {
		if err := fn(); err != nil {
			return res, mapFSError(err, tmpPath)
		}
	}
	if err := os.Rename(tmpPath, resolved); err != nil {
		return res, mapFSError(err, resolved)
	}
	renamed = true
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	res.Updated, res.SHA256 = true, actualHash
	return res, nil
}
func (u *AtomicBinaryUpdater) fetchExpectedHash(ctx context.Context, rel ReleaseInfo) (string, error) {
	resp, err := doHTTPGet(ctx, u.HTTPClient, u.Scrubber, rel.ChecksumAsset.DownloadURL, "")
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", wrapErr(ErrNetwork, fmt.Sprintf("SHA256SUMS HTTP %d", resp.StatusCode), nil)
	}
	verifier := u.Checksum
	if verifier == nil {
		verifier = &SHA256Verifier{}
	}
	m, err := verifier.ParseManifest(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", wrapErr(ErrChecksumMismatch, err.Error(), err)
	}
	if h, ok := m[rel.BinaryAsset.Name]; ok {
		return strings.ToLower(h), nil
	}
	return "", wrapErr(ErrChecksumAssetNotFound, "SHA256SUMS missing "+rel.BinaryAsset.Name, nil)
}
func (u *AtomicBinaryUpdater) downloadAndHash(ctx context.Context, a AssetInfo, dst io.Writer) (string, error) {
	resp, err := doHTTPGet(ctx, u.HTTPClient, u.Scrubber, a.DownloadURL, "")
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", wrapErr(ErrPartialDownload, fmt.Sprintf("asset HTTP %d", resp.StatusCode), nil)
	}
	h := sha256.New()
	n, err := io.Copy(dst, io.TeeReader(io.LimitReader(resp.Body, 256<<20), h))
	if err != nil {
		return "", wrapErr(ErrPartialDownload, scrubWith(u.Scrubber, err.Error()), err)
	}
	if a.Size > 0 && n != a.Size {
		return "", wrapErr(ErrPartialDownload, fmt.Sprintf("got %d bytes, want %d", n, a.Size), nil)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
