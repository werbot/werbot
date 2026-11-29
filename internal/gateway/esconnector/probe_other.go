//go:build !unix

package esconnector

import "net"

// peerClosed takes nc as open where the socket cannot be peeked at (the
// gateway runs on unix).
func peerClosed(net.Conn) bool { return false }
