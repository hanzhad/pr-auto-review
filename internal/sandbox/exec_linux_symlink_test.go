//go:build linux

package sandbox_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/sandbox"
)

func TestChildReplacesHomeDirWithSymlink(t *testing.T) {
	const otherSecret = "OTHER_WORKER_OAUTH_TOKEN"

	// Direct script verification (runs under any UID without skipping).
	base := t.TempDir()
	otherDir := filepath.Join(base, "other")
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatalf("mkdir otherDir: %v", err)
	}
	otherTok := filepath.Join(otherDir, "token.txt")
	if err := os.WriteFile(otherTok, []byte(otherSecret), 0o600); err != nil {
		t.Fatalf("write other token: %v", err)
	}
	homeSym := filepath.Join(base, "home-sym")
	if err := os.Symlink(otherDir, homeSym); err != nil {
		t.Fatalf("symlink home: %v", err)
	}

	harvOut, _ := exec.Command("/bin/sh", "-c", sandbox.SandboxHarvestScript(), "harvest-rv", homeSym, "65536", "token.txt").CombinedOutput()
	if strings.Contains(string(harvOut), otherSecret) {
		t.Fatalf("harvest script leaked symlink target secret: %q", string(harvOut))
	}
	if cleanOut, err := exec.Command("/bin/sh", "-c", sandbox.SandboxCleanupScript(), "rm-rv", homeSym).CombinedOutput(); err != nil {
		t.Fatalf("cleanup script failed: %v (%s)", err, cleanOut)
	}
	if _, err := os.Lstat(homeSym); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup script did not unlink symlink %q (err=%v)", homeSym, err)
	}
	if got, err := os.ReadFile(otherTok); err != nil || string(got) != otherSecret {
		t.Fatalf("cleanup script destroyed symlink target token: got=(%q, %v)", string(got), err)
	}

	// Full sandbox.Run attack simulation when running as root inside container.
	_, dockerErr := os.Stat("/.dockerenv")
	_, containerErr := os.Stat("/run/.containerenv")
	if os.Geteuid() == 0 && (dockerErr == nil || containerErr == nil) {
		cBase := t.TempDir()
		_ = os.Chmod(cBase, 0o755)
		workDir := filepath.Join(cBase, "work")
		rvParent := filepath.Join(cBase, "rv")
		cOther := filepath.Join(cBase, "other")
		for _, d := range []string{workDir, rvParent, cOther} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		_ = os.Chmod(workDir, 0o755)
		cTok := filepath.Join(cOther, "token.txt")
		if err := os.WriteFile(cTok, []byte(otherSecret), 0o600); err != nil {
			t.Fatalf("write cTok: %v", err)
		}
		for _, p := range []string{rvParent, cOther, cTok} {
			if err := os.Chown(p, 10002, 10002); err != nil {
				t.Fatalf("chown %s: %v", p, err)
			}
		}
		homeDir := filepath.Join(rvParent, "worker-home")
		res, err := sandbox.Run(context.Background(), sandbox.RunRequest{
			WorkDir:      workDir,
			MaterialDir:  workDir,
			HomeDir:      homeDir,
			Binary:       "/bin/sh",
			Args:         []string{"-c", `rm -rf -- "$HOME" && ln -s "$1" "$HOME"`, "attack", cOther},
			HarvestFiles: []string{"token.txt"},
		})
		if err != nil {
			t.Fatalf("sandbox.Run failed: %v (stderr=%q)", err, string(res.Stderr))
		}
		if got, ok := res.Harvested["token.txt"]; ok || strings.Contains(string(got), otherSecret) {
			t.Fatalf("sandbox.Run harvested symlink target secret: %q", string(got))
		}
		if _, err := os.Lstat(homeDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sandbox.Run left symlink %q behind (err=%v)", homeDir, err)
		}
		if got, err := os.ReadFile(cTok); err != nil || string(got) != otherSecret {
			t.Fatalf("sandbox.Run destroyed symlink target token: got=(%q, %v)", string(got), err)
		}
	}
}
