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

// TLS modes of database types.
const (
	tlsDisable    = "disable"
	tlsVerifyCA   = "verify-ca"
	tlsVerifyFull = "verify-full"
)

// ValidTLSMode reports whether *mode is "", disable, verify-ca or verify-full
// and caPEM suits it (verify-ca needs a valid CA). An empty mode becomes
// verify-full.
func ValidTLSMode(mode *string, caPEM string) bool {
	switch *mode {
	case "":
		*mode = tlsVerifyFull
	case tlsDisable, tlsVerifyCA, tlsVerifyFull:
	default:
		return false
	}
	return ValidCAPEM(caPEM, *mode == tlsVerifyCA)
}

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
