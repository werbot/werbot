package connectcli

import (
	"crypto/rand"
	"encoding/base64"
)

// NewToken is a local session token: "wls_" and 32 random bytes in base64url
// (47 characters). The prefix lets the gateway strip its Bearer form.
func NewToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails: crypto/rand.Read panics instead
	return "wls_" + base64.RawURLEncoding.EncodeToString(b)
}
