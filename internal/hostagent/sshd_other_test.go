//go:build !unix

package hostagent

import "testing"

// owner is empty where files have no unix owner.
func owner(*testing.T, string) string { return "" }
