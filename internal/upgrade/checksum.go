package upgrade

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

var checksumLineRe = regexp.MustCompile(`^([0-9a-fA-F]{64}) ([ *])(.+)$`)

type ChecksumVerifier interface {
	ParseManifest(r io.Reader) (map[string]string, error)
	VerifyReader(r io.Reader, expectedHex string) (string, error)
	VerifyFile(path, expectedHex string) (string, error)
}
type SHA256Verifier struct{}

func (v *SHA256Verifier) ParseManifest(r io.Reader) (map[string]string, error) {
	out, sc := make(map[string]string), bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		m := checksumLineRe.FindStringSubmatch(line)
		if m == nil || strings.TrimSpace(m[3]) == "" {
			return nil, fmt.Errorf("invalid SHA256SUMS line %d", n)
		}
		h, name := strings.ToLower(m[1]), strings.TrimSpace(m[3])
		if prev, ok := out[name]; ok && prev != h {
			return nil, fmt.Errorf("conflicting checksum for %q", name)
		}
		out[name] = h
	}
	if err := sc.Err(); err != nil || len(out) == 0 {
		return nil, fmt.Errorf("empty or unreadable SHA256SUMS: %v", err)
	}
	return out, nil
}
func (v *SHA256Verifier) VerifyReader(r io.Reader, expectedHex string) (string, error) {
	want, h := strings.ToLower(strings.TrimSpace(expectedHex)), sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if len(want) != 64 || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return got, wrapErr(ErrChecksumMismatch, fmt.Sprintf("expected %s, got %s", want, got), nil)
	}
	return got, nil
}
func (v *SHA256Verifier) VerifyFile(path, expectedHex string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return v.VerifyReader(f, expectedHex)
}
