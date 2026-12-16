package oauth_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// nonObjectClaims are claims parts that are valid JSON but not an object.
var nonObjectClaims = map[string]string{"null": "null", "array": `["a"]`, "string": `"a"`, "number": "1", "bool": "true"}

// signedJWT is a compact ES256 JWT of payload signed with key under kid.
func signedJWT(t *testing.T, key any, kid, payload string) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid))
	require.NoError(t, err)
	jws, err := signer.Sign([]byte(payload))
	require.NoError(t, err)
	token, err := jws.CompactSerialize()
	require.NoError(t, err)
	return token
}

// claimTokens are tokens with each non-object claims part: signed with the
// AS key, signed with a foreign key and with a signature that is no
// signature at all.
func claimTokens(t *testing.T, s stand) map[string]string {
	t.Helper()
	foreign, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	enc := base64.RawURLEncoding.EncodeToString
	out := map[string]string{}
	for name, claims := range nonObjectClaims {
		out["as-signed "+name] = signedJWT(t, s.key.Key(), s.key.ID(), claims)
		out["foreign-signed "+name] = signedJWT(t, foreign, "x", claims)
		out["unsigned "+name] = enc([]byte(`{"alg":"ES256","typ":"JWT"}`)) + "." + enc([]byte(claims)) + "." + enc([]byte("x"))
	}
	return out
}

// TestVerifyRefusesNonObjectClaims: a token whose claims part is not a JSON
// object is Unauthenticated for VerifyAccessToken and VerifyMCPAccessToken,
// whoever signed it, and never panics.
func TestVerifyRefusesNonObjectClaims(t *testing.T) {
	s := newStand(t)
	ctx := context.Background()
	_, err := s.p.VerifyAccessToken(ctx, signedJWT(t, s.key.Key(), s.key.ID(), `{"sub":"x"}`))
	require.ErrorIs(t, err, apperr.ErrUnauthenticated, "control: object claims reach the verifier and fail on their content")
	for name, token := range claimTokens(t, s) {
		assert.NotPanics(t, func() {
			_, err := s.p.VerifyAccessToken(ctx, token)
			assert.ErrorIs(t, err, apperr.ErrUnauthenticated, name)
			_, err = s.p.VerifyMCPAccessToken(ctx, token)
			assert.ErrorIs(t, err, apperr.ErrUnauthenticated, name)
		}, name)
	}
}

// answer is the status (0: no answer) and WWW-Authenticate of a response.
type answer struct {
	code int
	auth string
}

// oauthCall sends token as the Bearer and as the access_token of
// /oauth/userinfo, as the token of /oauth/revoke, as the subject or actor
// token of a token exchange, as the id_token_hint of /oauth/end_session and
// of /oauth/authorize, and returns each answer.
func oauthCall(t *testing.T, s stand, token string) map[string]answer {
	t.Helper()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(req *http.Request, err error) answer {
		require.NoError(t, err)
		if req.Method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		res, err := noRedirect.Do(req)
		if err != nil {
			return answer{}
		}
		_ = res.Body.Close()
		return answer{res.StatusCode, res.Header.Get("WWW-Authenticate")}
	}
	post := func(path string, form url.Values) answer {
		return do(http.NewRequest(http.MethodPost, s.srv.URL+path, strings.NewReader(form.Encode())))
	}
	exchange := func(param string) answer {
		form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "client_id": {"werbot-cli"},
			"subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"}, "subject_token": {"x"},
			"actor_token_type": {"urn:ietf:params:oauth:token-type:access_token"}}
		form.Set(param, token)
		return post("/oauth/token", form)
	}
	bearer, err := http.NewRequest(http.MethodGet, s.srv.URL+"/oauth/userinfo", http.NoBody)
	if err == nil {
		bearer.Header.Set("Authorization", "Bearer "+token)
	}
	_, challenge := pkce()
	return map[string]answer{
		"userinfo bearer":        do(bearer, err),
		"userinfo access_token":  post("/oauth/userinfo", url.Values{"access_token": {token}}),
		"revoke":                 post("/oauth/revoke", url.Values{"token": {token}, "client_id": {"werbot-cli"}}),
		"token exchange subject": exchange("subject_token"),
		"token exchange actor":   exchange("actor_token"),
		"end_session": do(http.NewRequest(http.MethodGet,
			s.srv.URL+"/oauth/end_session?"+url.Values{"id_token_hint": {token}}.Encode(), http.NoBody)),
		"authorize": do(http.NewRequest(http.MethodGet,
			authorizeURL(s.srv, testRedirect, challenge, url.Values{"id_token_hint": {token}}), http.NoBody)),
	}
}

// TestOAuthEndpointsRefuseNonObjectClaims: the /oauth/ endpoints that read
// a token refuse one whose claims part is not a JSON object, whoever signed
// it, instead of dropping the connection: userinfo with 401 invalid_token
// (RFC 6750 §3.1), the others with 400.
func TestOAuthEndpointsRefuseNonObjectClaims(t *testing.T) {
	s := newStand(t)
	for endpoint, a := range oauthCall(t, s, signedJWT(t, s.key.Key(), s.key.ID(), `{"sub":"x"}`)) {
		assert.NotZero(t, a.code, "control: %s answers a token with object claims", endpoint)
	}
	for name, token := range claimTokens(t, s) {
		for endpoint, a := range oauthCall(t, s, token) {
			if strings.HasPrefix(endpoint, "userinfo") {
				assert.Equal(t, answer{http.StatusUnauthorized, `Bearer error="invalid_token"`}, a, "%s on %s", name, endpoint)
				continue
			}
			assert.Equal(t, http.StatusBadRequest, a.code, "%s on %s", name, endpoint)
		}
	}
}
