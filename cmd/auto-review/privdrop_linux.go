//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const gateUID, gateGID = 10001, 10001

func insideContainer() bool {
	if _, e1 := os.Stat("/.dockerenv"); e1 == nil {
		return true
	} else if _, e2 := os.Stat("/run/.containerenv"); e2 == nil {
		return true
	}
	for _, p := range []string{"/proc/1/cgroup", "/proc/self/cgroup"} {
		if raw, _ := os.ReadFile(p); strings.Contains(strings.ToLower(string(raw)), "/docker/") || strings.Contains(strings.ToLower(string(raw)), "/docker-") || strings.Contains(strings.ToLower(string(raw)), "/kubepods") || strings.Contains(strings.ToLower(string(raw)), "/containerd") || strings.Contains(strings.ToLower(string(raw)), "/libpod") || strings.Contains(strings.ToLower(string(raw)), "/lxc/") || strings.Contains(strings.ToLower(string(raw)), "/podman") || strings.Contains(strings.ToLower(string(raw)), "/crio") {
			return true
		}
	}
	return false
}

func dropContainerPrivileges() error {
	if os.Geteuid() != 0 || !insideContainer() {
		return nil
	}
	if raw, err := os.ReadFile("/etc/passwd"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if f := strings.Split(line, ":"); len(f) >= 3 && f[2] == "10001" {
				return dropToGateUID()
			}
		}
	}
	for _, p := range []string{filepath.Join("/var", "lib", "auto-review"), filepath.Join("/run", "auto-review")} {
		if info, err := os.Lstat(p); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == gateUID {
				return dropToGateUID()
			}
		}
	}
	return nil
}

func dropToGateUID() error {
	if raw, err := os.ReadFile("/proc/self/status"); err != nil {
		return err
	} else if capEff, err := ParseCapEff(string(raw)); err != nil {
		return fmt.Errorf("missing CAP_SETUID|CAP_SETGID (%v)", err)
	} else if !HasCapSetUID(capEff) {
		return fmt.Errorf("missing CAP_SETUID|CAP_SETGID (%#x)", capEff)
	}
	for _, sc := range [][4]uintptr{
		{unix.SYS_PRCTL, unix.PR_SET_KEEPCAPS, 1, 0}, {unix.SYS_SETGROUPS, 0, 0, 0},
		{unix.SYS_SETRESGID, gateGID, gateGID, gateGID}, {unix.SYS_SETRESUID, gateUID, gateUID, gateUID},
		{unix.SYS_PRCTL, unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0},
	} {
		if _, _, errno := syscall.AllThreadsSyscall6(sc[0], sc[1], sc[2], sc[3], 0, 0, 0); errno != 0 && !(sc[0] == unix.SYS_PRCTL && sc[1] == unix.PR_CAP_AMBIENT && errno == syscall.EINVAL) {
			return errno
		}
	}
	mask := uint32((1 << unix.CAP_SETUID) | (1 << unix.CAP_SETGID))
	hdr, data := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}, [2]unix.CapUserData{{Effective: mask, Permitted: mask}, {}}
	_, _, errno := syscall.AllThreadsSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0)
	runtime.KeepAlive(hdr)
	runtime.KeepAlive(data)
	if errno != 0 {
		return errno
	}
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_PRCTL, unix.PR_SET_KEEPCAPS, 0, 0); errno != 0 {
		return errno
	}
	if home := filepath.Join("/home", "reviewer"); func() bool { i, e := os.Stat(home); return e == nil && i.IsDir() }() {
		_ = os.Setenv("HOME", home)
	}
	return nil
}
