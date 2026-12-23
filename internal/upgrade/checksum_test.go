package upgrade

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestParseManifestValid(t *testing.T) {
	hashA := sha256Hex([]byte("binary-a"))
	hashB := strings.ToUpper(sha256Hex([]byte("binary-b")))
	raw := hashA + "  auto-review-linux-amd64\n" +
		hashB + " *auto-review-darwin-arm64\n\n"

	v := &SHA256Verifier{}
	manifest, err := v.ParseManifest(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("ParseManifest unexpected error: %v", err)
	}
	if len(manifest) != 2 {
		t.Fatalf("len(manifest) = %d, want 2", len(manifest))
	}
	if manifest["auto-review-linux-amd64"] != hashA {
		t.Fatalf("linux-amd64 hash = %q, want %q", manifest["auto-review-linux-amd64"], hashA)
	}
	if manifest["auto-review-darwin-arm64"] != strings.ToLower(hashB) {
		t.Fatalf("darwin-arm64 hash = %q, want lowercase %q", manifest["auto-review-darwin-arm64"], strings.ToLower(hashB))
	}
}

func TestParseManifestRejectsInvalidAndConflicting(t *testing.T) {
	hashA := sha256Hex([]byte("a"))
	hashB := sha256Hex([]byte("b"))

	cases := []struct {
		name string
		raw  string
	}{
		{"empty manifest", ""},
		{"whitespace only", "   \n\n"},
		{"short hex", "deadbeef  auto-review-linux-amd64\n"},
		{"non-hex chars", strings.Repeat("z", 64) + "  auto-review-linux-amd64\n"},
		{"missing filename", hashA + "  \n"},
		{"single space separator", hashA + " auto-review-linux-amd64\n"},
		{"conflicting duplicate", hashA + "  auto-review-linux-amd64\n" + hashB + "  auto-review-linux-amd64\n"},
	}

	v := &SHA256Verifier{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := v.ParseManifest(strings.NewReader(tc.raw)); err == nil {
				t.Fatalf("ParseManifest(%q) expected error, got nil", tc.raw)
			}
		})
	}
}

func TestVerifyReaderAndFile(t *testing.T) {
	data := []byte("auto-review test payload")
	expected := sha256Hex(data)
	wrong := sha256Hex([]byte("different payload"))
	v := &SHA256Verifier{}

	actual, err := v.VerifyReader(bytes.NewReader(data), expected)
	if err != nil {
		t.Fatalf("VerifyReader match unexpected error: %v", err)
	}
	if actual != expected {
		t.Fatalf("VerifyReader actual = %q, want %q", actual, expected)
	}

	if _, err := v.VerifyReader(bytes.NewReader(data), wrong); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("VerifyReader mismatch err = %v, want ErrChecksumMismatch", err)
	}

	tmpFile := filepath.Join(t.TempDir(), "bin")
	if err := os.WriteFile(tmpFile, data, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	actualFile, err := v.VerifyFile(tmpFile, expected)
	if err != nil {
		t.Fatalf("VerifyFile match unexpected error: %v", err)
	}
	if actualFile != expected {
		t.Fatalf("VerifyFile actual = %q, want %q", actualFile, expected)
	}

	if _, err := v.VerifyFile(tmpFile, wrong); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("VerifyFile mismatch err = %v, want ErrChecksumMismatch", err)
	}
}
