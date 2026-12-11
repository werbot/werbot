package oauth

import (
	"encoding/json"

	jose "github.com/go-jose/go-jose/v4"
)

// SignJWT signs claims as a compact ES256 JWT (typ JWT, kid = ID()), so a
// relying party verifies it with the JWKS at /oauth/keys.
func (k *SigningKey) SignJWT(claims map[string]any) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	opts := (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", k.id)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: k.opaque}, opts)
	if err != nil {
		return "", err
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return jws.CompactSerialize()
}
