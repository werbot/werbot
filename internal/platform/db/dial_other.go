//go:build !linux

package db

import "syscall"

// userTimeout: only Linux has the option, elsewhere the system decides how long it sends again.
func userTimeout(string, string, syscall.RawConn) error { return nil }
