package sandbox_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
)

type homeFileInfo struct {
	name string
	mode fs.FileMode
}

func (f homeFileInfo) Name() string       { return f.name }
func (f homeFileInfo) Size() int64        { return 0 }
func (f homeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f homeFileInfo) ModTime() time.Time { return time.Time{} }
func (f homeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f homeFileInfo) Sys() any           { return nil }

func TestCheckHomeDirDirect(t *testing.T) {
	base := t.TempDir()
	validDir := filepath.Join(base, "valid-dir")
	missing := filepath.Join(base, "missing")
	regFile := filepath.Join(base, "file")
	symDir := filepath.Join(base, "sym-dir")
	dangling := filepath.Join(base, "dangling")
	if err := errors.Join(
		os.Mkdir(validDir, 0o700),
		os.WriteFile(regFile, []byte("x"), 0o600),
		os.Symlink(validDir, symDir),
		os.Symlink(missing, dangling),
	); err != nil {
		t.Fatalf("setup fixtures: %v", err)
	}

	for _, okPath := range []string{missing, validDir} {
		if err := sandbox.CheckHomeDirWith(okPath, sandbox.HomeCheckOptions{}); err != nil {
			t.Fatalf("CheckHomeDirWith(%q) = %v, want nil", okPath, err)
		}
	}
	for _, badPath := range []string{regFile, symDir, dangling} {
		if err := sandbox.CheckHomeDirWith(badPath, sandbox.HomeCheckOptions{}); !errors.Is(err, model.ErrPerimeterFailed) {
			t.Fatalf("CheckHomeDirWith(%q) = %v, want ErrPerimeterFailed", badPath, err)
		}
	}

	// Non-ErrPermission lstat error fails with ErrPerimeterFailed even as uid 10001 in container.
	rvCalled := false
	err := sandbox.CheckHomeDirWith(filepath.Join("/home", "rv", "probe-1"), sandbox.HomeCheckOptions{
		Lstat:           func(string) (fs.FileInfo, error) { return nil, os.ErrInvalid },
		InsideContainer: func() bool { return true },
		Geteuid:         func() int { return 10001 },
		StatUID:         func(fs.FileInfo) (uint32, bool) { return 10002, true },
		CheckAsRV:       func(string) error { rvCalled = true; return nil },
	})
	if !errors.Is(err, model.ErrPerimeterFailed) || rvCalled {
		t.Fatalf("non-ErrPermission got err=%v rvCalled=%v, want ErrPerimeterFailed without rv check", err, rvCalled)
	}
}

func TestCheckHomeDirPermissionFallback(t *testing.T) {
	rvParent := filepath.Join("/home", "rv")
	rvHome := filepath.Join(rvParent, "auto-review-probe-rv-1")
	const validDirMode = fs.ModeDir | 0o700

	cases := []struct {
		name       string
		inside     bool
		euid       int
		pMode      fs.FileMode
		pErr       error
		pUID       uint32
		uidOK      bool
		rvErr      error
		wantErr    bool
		wantRVCall bool
	}{
		{name: "outside-container-eacces-rejected", inside: false, euid: 10001, pMode: validDirMode, pUID: 10002, uidOK: true, wantErr: true},
		{name: "inside-container-euid-0-eacces-rejected", inside: true, euid: 0, pMode: validDirMode, pUID: 10002, uidOK: true, wantErr: true},
		{name: "inside-container-euid-1000-eacces-rejected", inside: true, euid: 1000, pMode: validDirMode, pUID: 10002, uidOK: true, wantErr: true},
		{name: "inside-container-euid-10001-rv-confirms-absent-or-dir", inside: true, euid: 10001, pMode: validDirMode, pUID: 10002, uidOK: true, wantRVCall: true},
		{name: "inside-container-euid-10001-rv-rejects-symlink-or-nondir", inside: true, euid: 10001, pMode: validDirMode, pUID: 10002, uidOK: true, rvErr: errors.New("symlink or non-dir"), wantErr: true, wantRVCall: true},
		{name: "parent-wrong-uid", inside: true, euid: 10001, pMode: validDirMode, pUID: 10001, uidOK: true, wantErr: true},
		{name: "parent-uid-unknown", inside: true, euid: 10001, pMode: validDirMode, uidOK: false, wantErr: true},
		{name: "parent-wrong-perms-0755", inside: true, euid: 10001, pMode: fs.ModeDir | 0o755, pUID: 10002, uidOK: true, wantErr: true},
		{name: "parent-is-symlink", inside: true, euid: 10001, pMode: fs.ModeSymlink | 0o700, pUID: 10002, uidOK: true, wantErr: true},
		{name: "parent-is-regular-file", inside: true, euid: 10001, pMode: 0o700, pUID: 10002, uidOK: true, wantErr: true},
		{name: "parent-lstat-error", inside: true, euid: 10001, pErr: os.ErrNotExist, pUID: 10002, uidOK: true, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rvCalled := false
			var rvTarget string
			err := sandbox.CheckHomeDirWith(rvHome, sandbox.HomeCheckOptions{
				Lstat: func(p string) (fs.FileInfo, error) {
					switch p {
					case rvHome:
						return nil, os.ErrPermission
					case rvParent:
						if tc.pErr != nil {
							return nil, tc.pErr
						}
						return homeFileInfo{name: "rv", mode: tc.pMode}, nil
					default:
						return nil, os.ErrNotExist
					}
				},
				InsideContainer: func() bool { return tc.inside },
				Geteuid:         func() int { return tc.euid },
				StatUID:         func(fs.FileInfo) (uint32, bool) { return tc.pUID, tc.uidOK },
				CheckAsRV: func(p string) error {
					rvCalled = true
					rvTarget = p
					return tc.rvErr
				},
			})
			if tc.wantErr {
				if !errors.Is(err, model.ErrPerimeterFailed) {
					t.Fatalf("got err=%v, want ErrPerimeterFailed", err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if rvCalled != tc.wantRVCall {
				t.Fatalf("CheckAsRV called=%v, want %v", rvCalled, tc.wantRVCall)
			}
			if rvCalled && rvTarget != rvHome {
				t.Fatalf("CheckAsRV target=%q, want %q", rvTarget, rvHome)
			}
		})
	}
}

func TestSeedScriptRejectsSymlinkHome(t *testing.T) {
	raw, err := os.ReadFile("exec_linux.go")
	if err != nil {
		t.Fatalf("read exec_linux.go: %v", err)
	}
	src := strings.ReplaceAll(string(raw), `\"`, `"`)
	_, afterSeed, ok := strings.Cut(src, "seedScript")
	if !ok {
		t.Fatal("exec_linux.go missing seedScript")
	}
	seedBlock, _, _ := strings.Cut(afterSeed, "harvScript")
	guardIdx := strings.Index(seedBlock, `[ ! -L "$h" ]`)
	mkdirIdx := strings.Index(seedBlock, `mkdir -p "$h/tmp"`)
	if guardIdx < 0 || mkdirIdx < 0 || guardIdx > mkdirIdx {
		t.Fatalf(`exec_linux.go seedScript must guard [ ! -L "$h" ] before mkdir -p "$h/tmp"`)
	}
}
