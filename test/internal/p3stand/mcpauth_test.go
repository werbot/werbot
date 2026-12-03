package p3stand

import (
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMCPTokenHelpers covers the pure parts of MCPToken: the PKCE S256 pair,
// the code of the redirect to the client and the move of a server URL onto
// the harness's base.
func TestMCPTokenHelpers(t *testing.T) {
	t.Run("pkce", func(t *testing.T) {
		verifier, challenge := pkce()
		assert.Len(t, verifier, 43, "32 random bytes, base64url without padding")
		sum := sha256.Sum256([]byte(verifier))
		assert.Equal(t, base64.RawURLEncoding.EncodeToString(sum[:]), challenge)
		other, _ := pkce()
		assert.NotEqual(t, verifier, other, "a fresh verifier per flow")
	})
	t.Run("code", func(t *testing.T) {
		for _, tc := range []struct{ query, err string }{
			{"code=c1&state=s1&iss=x", ""},
			{"code=c1&state=s2", "state"},
			{"state=s1", "no code"},
			{"error=access_denied&error_description=no&state=s1", "access_denied"},
		} {
			code, err := codeFrom(&url.URL{Scheme: "http", Host: "127.0.0.1:9", Path: "/cb", RawQuery: tc.query}, "s1")
			if tc.err == "" {
				require.NoError(t, err, tc.query)
				assert.Equal(t, "c1", code)
				continue
			}
			assert.ErrorContains(t, err, tc.err, tc.query)
		}
	})
	t.Run("onBase", func(t *testing.T) {
		got, err := onBase("http://127.0.0.1:8080", "http://nginx/oauth/callback?id=1&x=%2F")
		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:8080/oauth/callback?id=1&x=%2F", got)
		got, err = onBase("http://127.0.0.1:8080", "/cli/authorize?id=2")
		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:8080/cli/authorize?id=2", got)
	})
}
