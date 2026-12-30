package gateway

import "golang.org/x/sys/unix"

// sendQueue is the number of bytes in the socket fd that the peer did not confirm yet.
func sendQueue(fd int) (int, error) { return unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_NWRITE) }
