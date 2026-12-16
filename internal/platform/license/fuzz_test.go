package license_test

import (
	"crypto/ed25519"
	"encoding/json"
	"testing"

	"github.com/werbot/werbot/internal/platform/license"
)

// FuzzParse: any input never panics; an accepted token has a 64-byte
// signature and a payload that is one valid JSON value.
func FuzzParse(f *testing.F) {
	_, priv := newKey(f)
	tok := sign(f, payload(), priv)
	f.Add(tok)
	f.Add(" \n" + tok + "\n")
	f.Add(tok[:len(tok)/2])
	f.Add("a.b.c")
	f.Add("!!.x")
	f.Add("")
	f.Fuzz(func(t *testing.T, tok string) {
		_, payload, sig, err := license.Parse(tok)
		if err != nil {
			return
		}
		if len(sig) != ed25519.SignatureSize {
			t.Fatalf("accepted signature of %d bytes", len(sig))
		}
		var v any
		if err := json.Unmarshal(payload, &v); err != nil {
			t.Fatalf("accepted payload is not JSON: %v", err)
		}
	})
}
