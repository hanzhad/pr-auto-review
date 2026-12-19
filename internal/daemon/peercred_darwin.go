//go:build darwin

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
	var cred *unix.Xucred
	var sErr error
	if raw, err := uc.SyscallConn(); err != nil || raw.Control(func(fd uintptr) { cred, sErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED) }) != nil || sErr != nil || cred.Version != 0 {
		return errors.New("peercred failed")
	}
	return CheckPeerUID(int(cred.Uid), os.Geteuid())
}
