//go:build !linux && !darwin

package daemon

import (
	"errors"
	"net"
)

func verifyPeerCred(net.Conn) error { return errors.New("peercred unsupported") }
