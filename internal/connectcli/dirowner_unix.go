//go:build !windows

package connectcli

import (
	"os"
	"syscall"
)

// ownedByMe reports whether fi's owner is this process's user; tests swap it.
var ownedByMe = func(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st != nil && int(st.Uid) == os.Getuid()
}
