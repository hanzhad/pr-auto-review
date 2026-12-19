//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDropToGateUIDSubprocess(t *testing.T) {
	if os.Getenv("GO_WANT_PRIVDROP_HELPER") != "1" {
		if os.Geteuid() != 0 {
			t.Skip("requires uid 0")
		}
		raw, err := os.ReadFile("/proc/self/status")
		if err != nil {
			t.Fatalf("read /proc/self/status: %v", err)
		}
		capEff, err := ParseCapEff(string(raw))
		if err != nil || !HasCapSetUID(capEff) {
			t.Skip("requires CAP_SETUID|CAP_SETGID")
		}
		bin := filepath.Join(t.TempDir(), "privdrop.test")
		build := exec.Command("go", "test", "-c", "-o", bin, ".")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build CGO_ENABLED=0 test binary: %v\n%s", err, out)
		}
		cmd := exec.Command(bin, "-test.run=^TestDropToGateUIDSubprocess$")
		cmd.Env = append(os.Environ(), "GO_WANT_PRIVDROP_HELPER=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("privdrop subprocess failed: %v\n%s", err, out)
		}
		return
	}

	if err := dropToGateUID(); err != nil {
		t.Fatalf("dropToGateUID: %v", err)
	}
	if os.Getuid() != gateUID || os.Geteuid() != gateUID || os.Getgid() != gateGID || os.Getegid() != gateGID {
		t.Fatalf("unexpected ids after privdrop: uid=%d euid=%d gid=%d egid=%d", os.Getuid(), os.Geteuid(), os.Getgid(), os.Getegid())
	}
	if groups, err := os.Getgroups(); err != nil || len(groups) != 0 {
		t.Fatalf("expected empty supplementary groups, got %v (err=%v)", groups, err)
	}
	keepcaps, err := unix.PrctlRetInt(unix.PR_GET_KEEPCAPS, 0, 0, 0, 0)
	if err != nil || keepcaps != 0 {
		t.Fatalf("expected PR_GET_KEEPCAPS=0, got %d (err=%v)", keepcaps, err)
	}
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatalf("read /proc/self/status: %v", err)
	}
	for _, want := range []string{
		"CapInh:\t0000000000000000",
		"CapPrm:\t00000000000000c0",
		"CapEff:\t00000000000000c0",
		"CapAmb:\t0000000000000000",
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("status missing %q:\n%s", want, raw)
		}
	}

	// Verify uid 10001 with CAP_SETUID|CAP_SETGID can still spawn uid 10002 with zero caps.
	child := exec.Command("/bin/cat", "/proc/self/status")
	child.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: 10002, Gid: 10002, Groups: []uint32{}},
	}
	childOut, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("uid 10002 grandchild from uid 10001 failed: %v\n%s", err, childOut)
	}
	for _, want := range []string{
		"Uid:\t10002\t10002\t10002\t10002",
		"CapInh:\t0000000000000000",
		"CapPrm:\t0000000000000000",
		"CapEff:\t0000000000000000",
		"CapAmb:\t0000000000000000",
	} {
		if !strings.Contains(string(childOut), want) {
			t.Fatalf("uid 10002 grandchild missing %q:\n%s", want, childOut)
		}
	}
}
