//go:build !linux

package web

import "net"

// magpieKeyPeerIdentityFromConn fails closed on platforms without Linux
// SO_PEERCRED. Production containers are Linux; tests override the broker's
// peerIdentity seam instead of weakening the default.
func magpieKeyPeerIdentityFromConn(net.Conn) (magpieKeyPeer, bool) {
	return magpieKeyPeer{}, false
}
