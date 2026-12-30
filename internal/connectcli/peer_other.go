//go:build !linux

package connectcli

import "net"

// peerUID is nil off Linux: there the peer process of a local port is not checked.
var peerUID func(net.Conn) (int, error)
