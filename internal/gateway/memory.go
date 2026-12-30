package gateway

import "math"

// defaultMemory stands for GOMEMLIMIT when none is set. The heap may then grow to twice of
// what is in use before it is collected.
const defaultMemory = 1 << 30

// MemoryShares splits a process with GOMEMLIMIT limit: window is for the unread input of all
// SSH connections, commands for the commands in clusters. What is left is for the process and
// its sessions. Outside the shares are the streams of the relay, up to tunnelStreamBuffer
// each, and the socket buffers of the kernel. The table of docs/scaling.md has the numbers.
func MemoryShares(limit int64) (window, commands int64) {
	if limit == math.MaxInt64 { // none is set
		limit = defaultMemory
	}
	return limit / 4, limit / 8 * 3
}
