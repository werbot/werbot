//go:build !unix

package dbproxy

import "net"

// PeerClosed takes nc as open where the socket cannot be peeked at (the
// gateway runs on unix).
func PeerClosed(net.Conn) bool { return false }
