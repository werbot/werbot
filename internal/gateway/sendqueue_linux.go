package gateway

import "golang.org/x/sys/unix"

// sendQueue is the number of bytes in the socket fd that the peer did not confirm yet.
func sendQueue(fd int) (int, error) { return unix.IoctlGetInt(fd, unix.TIOCOUTQ) }
