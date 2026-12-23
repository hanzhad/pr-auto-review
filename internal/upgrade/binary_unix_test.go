//go:build linux || darwin

package upgrade

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func assertNoTmpLeftovers(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") || strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("found leftover temp file %q in %q", e.Name(), dir)
		}
	}
}

func makeTestRelease(baseURL, tag, assetName string, size int64) ReleaseInfo {
	ver, _ := ParseStrictVersion(tag)
	return ReleaseInfo{
		Tag:           tag,
		Version:       ver,
		ImageTag:      ver.Canonical(),
		BinaryAsset:   AssetInfo{Name: assetName, DownloadURL: baseURL + "/" + assetName, Size: size},
		ChecksumAsset: AssetInfo{Name: "SHA256SUMS", DownloadURL: baseURL + "/SHA256SUMS", Size: 0},
	}
}

func TestBinaryUpdaterAtomicReplacementPreservesSymlinkAndMode(t *testing.T) {
	dir := t.TempDir()
	realPath := filepath.Join(dir, "auto-review-real")
	linkPath := filepath.Join(dir, "auto-review")

	oldBytes := []byte("old-binary-v2.3.0")
	newBytes := []byte("new-binary-v2.4.0-payload")
	newHash := sha256Hex(newBytes)

	if err := os.WriteFile(realPath, oldBytes, 0o750); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/SHA256SUMS":
			_, _ = w.Write([]byte(newHash + "  auto-review-linux-amd64\n"))
		case "/auto-review-linux-amd64":
			_, _ = w.Write(newBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	updater := &AtomicBinaryUpdater{
		HTTPClient: srv.Client(),
		Checksum:   &SHA256Verifier{},
	}
	res, err := updater.Update(context.Background(), BinaryUpdateRequest{
		Release:        makeTestRelease(srv.URL, "v2.4.0", "auto-review-linux-amd64", int64(len(newBytes))),
		CurrentVersion: "v2.3.0",
		TargetPath:     linkPath,
	})
	if err != nil {
		t.Fatalf("Update unexpected error: %v", err)
	}
	if !res.Updated {
		t.Fatalf("res.Updated = false, want true")
	}
	if string(res.Action) != "upgrade" {
		t.Fatalf("res.Action = %q, want upgrade", res.Action)
	}
	if res.SHA256 != newHash {
		t.Fatalf("res.SHA256 = %q, want %q", res.SHA256, newHash)
	}

	linkTarget, err := os.Readlink(linkPath)
	if err != nil {
		t.Fatalf("Readlink(%q): %v (symlink must be preserved)", linkPath, err)
	}
	if linkTarget != realPath {
		t.Fatalf("symlink target = %q, want %q", linkTarget, realPath)
	}

	info, err := os.Stat(realPath)
	if err != nil {
		t.Fatalf("Stat(%q): %v", realPath, err)
	}
	if info.Mode().Perm() != 0o750 {
		t.Fatalf("mode = %o, want 0750", info.Mode().Perm())
	}

	gotBytes, err := os.ReadFile(realPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", realPath, err)
	}
	if !bytes.Equal(gotBytes, newBytes) {
		t.Fatalf("binary content mismatch: got %q, want %q", string(gotBytes), string(newBytes))
	}
	assertNoTmpLeftovers(t, dir)
}

func TestBinaryUpdaterDryRunPreservesActionWithZeroDownloads(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "auto-review")
	oldBytes := []byte("existing-binary")
	if err := os.WriteFile(binPath, oldBytes, 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	updater := &AtomicBinaryUpdater{HTTPClient: srv.Client(), Checksum: &SHA256Verifier{}}
	cases := []struct {
		name       string
		current    string
		target     string
		force      bool
		explicit   bool
		wantAction string
	}{
		{"dry run upgrade", "v2.3.0", "v2.4.0", false, false, "upgrade"},
		{"dry run up_to_date", "v2.4.0", "v2.4.0", false, false, "up_to_date"},
		{"dry run force_reinstall", "v2.4.0", "v2.4.0", true, false, "force_reinstall"},
		{"dry run explicit downgrade", "v2.5.0", "v2.4.0", false, true, "downgrade"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := updater.Update(context.Background(), BinaryUpdateRequest{
				Release:         makeTestRelease(srv.URL, tc.target, "auto-review-linux-amd64", 10),
				CurrentVersion:  tc.current,
				TargetPath:      binPath,
				Force:           tc.force,
				ExplicitVersion: tc.explicit,
				DryRun:          true,
			})
			if err != nil {
				t.Fatalf("Update(DryRun) unexpected error: %v", err)
			}
			if res.Updated {
				t.Fatalf("res.Updated = true on DryRun, want false")
			}
			if string(res.Action) != tc.wantAction {
				t.Fatalf("res.Action = %q, want %q", res.Action, tc.wantAction)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("DryRun made %d HTTP requests, want 0", hits.Load())
	}
	assertNoTmpLeftovers(t, dir)
}

func TestBinaryUpdaterIdempotencyForceAndExplicitDowngrade(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "auto-review")
	oldBytes := []byte("old-binary")
	newBytes := []byte("new-binary-content")
	newHash := sha256Hex(newBytes)

	if err := os.WriteFile(binPath, oldBytes, 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/SHA256SUMS":
			_, _ = w.Write([]byte(newHash + "  auto-review-linux-amd64\n"))
		case "/auto-review-linux-amd64":
			_, _ = w.Write(newBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	updater := &AtomicBinaryUpdater{HTTPClient: srv.Client(), Checksum: &SHA256Verifier{}}
	rel := makeTestRelease(srv.URL, "v2.4.0", "auto-review-linux-amd64", int64(len(newBytes)))

	res, err := updater.Update(context.Background(), BinaryUpdateRequest{
		Release:        rel,
		CurrentVersion: "v2.4.0",
		TargetPath:     binPath,
	})
	if err != nil {
		t.Fatalf("idempotent Update unexpected error: %v", err)
	}
	if res.Updated || string(res.Action) != "up_to_date" {
		t.Fatalf("idempotent Update = (%v, %q), want (false, up_to_date)", res.Updated, res.Action)
	}
	if hits.Load() != 0 {
		t.Fatalf("idempotent Update made %d requests, want 0", hits.Load())
	}

	res, err = updater.Update(context.Background(), BinaryUpdateRequest{
		Release:        rel,
		CurrentVersion: "v2.4.0",
		TargetPath:     binPath,
		Force:          true,
	})
	if err != nil {
		t.Fatalf("force Update unexpected error: %v", err)
	}
	if !res.Updated || string(res.Action) != "force_reinstall" {
		t.Fatalf("force Update = (%v, %q), want (true, force_reinstall)", res.Updated, res.Action)
	}

	hits.Store(0)
	res, err = updater.Update(context.Background(), BinaryUpdateRequest{
		Release:         rel,
		CurrentVersion:  "v2.5.0",
		TargetPath:      binPath,
		ExplicitVersion: true,
	})
	if err != nil {
		t.Fatalf("explicit downgrade Update unexpected error: %v", err)
	}
	if !res.Updated || string(res.Action) != "downgrade" {
		t.Fatalf("explicit downgrade = (%v, %q), want (true, downgrade)", res.Updated, res.Action)
	}
	assertNoTmpLeftovers(t, dir)
}

func TestBinaryUpdaterChecksumMismatchAndPartialDownloadCleanup(t *testing.T) {
	t.Run("checksum mismatch leaves old binary intact", func(t *testing.T) {
		dir := t.TempDir()
		binPath := filepath.Join(dir, "auto-review")
		oldBytes := []byte("keep-me-intact")
		badPayload := []byte("corrupted-download")
		wrongHash := sha256Hex([]byte("expected-different-bytes"))

		if err := os.WriteFile(binPath, oldBytes, 0o755); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/SHA256SUMS":
				_, _ = w.Write([]byte(wrongHash + "  auto-review-linux-amd64\n"))
			case "/auto-review-linux-amd64":
				_, _ = w.Write(badPayload)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		updater := &AtomicBinaryUpdater{HTTPClient: srv.Client(), Checksum: &SHA256Verifier{}}
		_, err := updater.Update(context.Background(), BinaryUpdateRequest{
			Release:        makeTestRelease(srv.URL, "v2.4.0", "auto-review-linux-amd64", int64(len(badPayload))),
			CurrentVersion: "v2.3.0",
			TargetPath:     binPath,
		})
		if !errors.Is(err, ErrChecksumMismatch) {
			t.Fatalf("err = %v, want ErrChecksumMismatch", err)
		}

		got, _ := os.ReadFile(binPath)
		if !bytes.Equal(got, oldBytes) {
			t.Fatalf("old binary was modified: got %q, want %q", string(got), string(oldBytes))
		}
		assertNoTmpLeftovers(t, dir)
	})

	t.Run("truncated body returns ErrPartialDownload", func(t *testing.T) {
		dir := t.TempDir()
		binPath := filepath.Join(dir, "auto-review")
		oldBytes := []byte("keep-me-intact")
		fullPayload := []byte("this-is-the-full-binary-payload")
		truncated := fullPayload[:10]
		fullHash := sha256Hex(fullPayload)

		if err := os.WriteFile(binPath, oldBytes, 0o755); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/SHA256SUMS":
				_, _ = w.Write([]byte(fullHash + "  auto-review-linux-amd64\n"))
			case "/auto-review-linux-amd64":
				_, _ = w.Write(truncated)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		updater := &AtomicBinaryUpdater{HTTPClient: srv.Client(), Checksum: &SHA256Verifier{}}
		_, err := updater.Update(context.Background(), BinaryUpdateRequest{
			Release:        makeTestRelease(srv.URL, "v2.4.0", "auto-review-linux-amd64", int64(len(fullPayload))),
			CurrentVersion: "v2.3.0",
			TargetPath:     binPath,
		})
		if !errors.Is(err, ErrPartialDownload) {
			t.Fatalf("err = %v, want ErrPartialDownload", err)
		}

		got, _ := os.ReadFile(binPath)
		if !bytes.Equal(got, oldBytes) {
			t.Fatalf("old binary was modified: got %q, want %q", string(got), string(oldBytes))
		}
		assertNoTmpLeftovers(t, dir)
	})
}
