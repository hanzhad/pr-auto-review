package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCheckDockerSocket(t *testing.T) {
	dir := t.TempDir()

	missing := filepath.Join(dir, "docker.sock")
	if err := CheckDockerSocket(missing); err != nil {
		t.Fatalf("expected nil for absent socket %q, got %v", missing, err)
	}

	regFile := filepath.Join(dir, "present.sock")
	if err := os.WriteFile(regFile, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := CheckDockerSocket(regFile); err == nil {
		t.Fatalf("expected error when socket path exists as file %q", regFile)
	}

	subDir := filepath.Join(dir, "dir.sock")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := CheckDockerSocket(subDir); err == nil {
		t.Fatalf("expected error when socket path exists as directory %q", subDir)
	}

	linkToFile := filepath.Join(dir, "link.sock")
	if err := os.Symlink(regFile, linkToFile); err != nil {
		t.Fatalf("Symlink to file: %v", err)
	}
	if err := CheckDockerSocket(linkToFile); err == nil {
		t.Fatalf("expected error when socket path is symlink %q", linkToFile)
	}

	dangling := filepath.Join(dir, "dangling.sock")
	if err := os.Symlink(filepath.Join(dir, "missing-target"), dangling); err != nil {
		t.Fatalf("Symlink dangling: %v", err)
	}
	if err := CheckDockerSocket(dangling); err == nil {
		t.Fatalf("expected error when socket path is dangling symlink %q", dangling)
	}
}

func TestParseCapEffAndHasCapSetUID(t *testing.T) {
	parseCases := []struct {
		name    string
		status  string
		want    uint64
		wantErr bool
	}{
		{
			name:   "docker-default-caps",
			status: "Name:\tauto-review\nUid:\t0\t0\t0\t0\nCapEff:\t00000000a80425fb\nCapAmb:\t0000000000000000\n",
			want:   0x00000000a80425fb,
		},
		{
			name:   "setuid-setgid-only",
			status: "CapPrm:\t00000000000000c0\nCapEff:\t00000000000000c0\n",
			want:   0xc0,
		},
		{
			name:   "zero-caps",
			status: "CapEff:\t0000000000000000\n",
			want:   0,
		},
		{
			name:    "missing-capeff",
			status:  "Name:\tauto-review\nUid:\t10002\t10002\t10002\t10002\n",
			wantErr: true,
		},
		{
			name:    "invalid-hex",
			status:  "CapEff:\tnot-hex\n",
			wantErr: true,
		},
	}

	for _, tc := range parseCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseCapEff(tc.status)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s, got %#x", tc.name, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseCapEff(%s) failed: %v", tc.name, err)
			}
			if got != tc.want {
				t.Fatalf("ParseCapEff(%s) = %#x, want %#x", tc.name, got, tc.want)
			}
		})
	}

	capCases := []struct {
		capEff uint64
		want   bool
	}{
		{0x0000000000000000, false},
		{0x0000000000000040, false}, // CAP_SETGID only, no CAP_SETUID
		{0x00000000000000c0, true},  // CAP_SETUID | CAP_SETGID
		{0x00000000a80425fb, true},  // container default mask
	}
	for _, tc := range capCases {
		if got := HasCapSetUID(tc.capEff); got != tc.want {
			t.Errorf("HasCapSetUID(%#x) = %v, want %v", tc.capEff, got, tc.want)
		}
	}

	if runtime.GOOS == "linux" {
		raw, err := os.ReadFile("/proc/self/status")
		if err != nil {
			t.Fatalf("read /proc/self/status: %v", err)
		}
		if _, err := ParseCapEff(string(raw)); err != nil {
			t.Fatalf("ParseCapEff on /proc/self/status failed: %v", err)
		}
	}
}
