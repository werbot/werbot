package oauth_test

import (
	"encoding/json"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SignJWT signs claims as a compact ES256 JWT that the provider's JWKS
// verifies: alg ES256, kid of the key, typ JWT, the claims unchanged.
func TestSignJWT(t *testing.T) {
	s := newStand(t)
	claims := map[string]any{"iss": s.srv.URL, "sub": "u1", "aud": "https://mcp.example/mcp", "iat": float64(1700000000)}
	token, err := s.key.SignJWT(claims)
	require.NoError(t, err)

	body, _ := getJSON(t, s.srv.URL+"/oauth/keys")
	var set jose.JSONWebKeySet
	require.NoError(t, json.Unmarshal(body, &set))
	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
	require.NoError(t, err)
	h := jws.Signatures[0].Header
	assert.Equal(t, s.key.ID(), h.KeyID)
	assert.Equal(t, "ES256", h.Algorithm)
	assert.Equal(t, "JWT", h.ExtraHeaders[jose.HeaderType])
	keys := set.Key(h.KeyID)
	require.Len(t, keys, 1)
	payload, err := jws.Verify(keys[0])
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(payload, &got))
	assert.Equal(t, claims, got)
}
