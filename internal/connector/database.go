package connector

import (
	"crypto/x509"
	"path"
)

// Limits shared by database resource types.
const (
	maxDatabaseGlobs = 64
	maxCAPEMSize     = 65536
)

// ValidDatabaseGlobs reports whether globs holds at most 64 valid path.Match
// patterns of 1 to maxName bytes each.
func ValidDatabaseGlobs(globs []string, maxName int) bool {
	if len(globs) > maxDatabaseGlobs {
		return false
	}
	for _, g := range globs {
		if _, err := path.Match(g, ""); g == "" || len(g) > maxName || err != nil {
			return false
		}
	}
	return true
}

// ValidCAPEM reports whether pem is empty (and not required) or at most 65536
// bytes of PEM that hold at least one certificate.
func ValidCAPEM(pem string, required bool) bool {
	if pem == "" {
		return !required
	}
	return len(pem) <= maxCAPEMSize && x509.NewCertPool().AppendCertsFromPEM([]byte(pem))
}
