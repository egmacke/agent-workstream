//go:build !linux

package claude

import "net"

// checkPeerUID: elsewhere the socket's 0700 directory keeps other users out.
func checkPeerUID(net.Conn) error { return nil }
