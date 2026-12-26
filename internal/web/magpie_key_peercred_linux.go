//go:build linux

package web

import (
	"net"
	"syscall"
)

func magpieKeyPeerIdentityFromConn(conn net.Conn) (magpieKeyPeer, bool) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return magpieKeyPeer{}, false
	}
	rawConn, err := unixConn.SyscallConn()
	if err != nil {
		return magpieKeyPeer{}, false
	}
	var credential *syscall.Ucred
	var credErr error
	if err := rawConn.Control(func(fd uintptr) {
		credential, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil || credErr != nil || credential == nil {
		return magpieKeyPeer{}, false
	}
	return magpieKeyPeer{PID: int(credential.Pid), UID: credential.Uid}, true
}
