//go:build linux

package daemon

import (
	"errors"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

func verifyPeerCred(conn net.Conn) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("not unix socket")
	}
	var cred *unix.Ucred
	var sErr error
	if raw, err := uc.SyscallConn(); err != nil || raw.Control(func(fd uintptr) { cred, sErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }) != nil || sErr != nil {
		return errors.New("peercred failed")
	}
	return CheckPeerUID(int(cred.Uid), os.Geteuid())
}
