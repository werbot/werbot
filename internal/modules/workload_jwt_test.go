package modules

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/sdk"
)

const (
	testIssuer = "https://werbot.example.test"
	testWebURL = "https://app.werbot.example.test/"
)

// signingKey is the AS signing key of a fresh database.
func signingKey(t *testing.T) *oauth.SigningKey {
	t.Helper()
	pool, _ := dbtest.New(t)
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32), nil)
	require.NoError(t, err)
	require.NoError(t, oauth.EnsureSigningKey(t.Context(), pool, box))
	keys, err := oauth.LoadKeys(t.Context(), pool, box, nil)
	require.NoError(t, err)
	return keys.Signing(time.Now())
}

// workloadHost is the sdk.Host of one module after Init, signing with key
// (nil: no AS key).
func workloadHost(t *testing.T, key *oauth.SigningKey) sdk.Host {
	t.Helper()
	cfg := Config{Issuer: testIssuer, WebURL: testWebURL, Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}}
	if key != nil {
		cfg.SignJWT = key.SignJWT
	}
	var h sdk.Host
	mod := sdk.Module{Name: "jwt", Init: func(_ context.Context, host sdk.Host) error { h = host; return nil }}
	require.NoError(t, New(cfg, []sdk.Module{mod}).Init(t.Context(), nil, nil))
	return h
}

// verified checks the ES256 signature of token with key and returns its
// header kid and claims.
func verified(t *testing.T, key *oauth.SigningKey, token string) (string, map[string]any) {
	t.Helper()
	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
	require.NoError(t, err)
	payload, err := jws.Verify(key.Public())
	require.NoError(t, err)
	var c map[string]any
	require.NoError(t, json.Unmarshal(payload, &c))
	return jws.Signatures[0].Header.KeyID, c
}

// TestIssueWorkloadJWT: after Init a module gets an ES256 JWT of the AS key
// for its audience: iss the issuer, sub module:<subject>, 5 minutes, nbf =
// iat and a new jti per call.
func TestIssueWorkloadJWT(t *testing.T) {
	key := signingKey(t)
	h := workloadHost(t, key)
	sub := "audit_sink:01900000-0000-7000-8000-0000000000aa"
	token, err := h.IssueWorkloadJWT(t.Context(), "api://AzureADTokenExchange", sub)
	require.NoError(t, err)
	kid, c := verified(t, key, token)
	assert.Equal(t, key.ID(), kid)
	assert.Equal(t, testIssuer, c["iss"])
	assert.Equal(t, "module:"+sub, c["sub"])
	assert.Equal(t, "api://AzureADTokenExchange", c["aud"])
	assert.EqualValues(t, 300, c["exp"].(float64)-c["iat"].(float64))
	assert.Equal(t, c["iat"], c["nbf"])
	assert.NotContains(t, c, "werbot_org")

	again, err := h.IssueWorkloadJWT(t.Context(), "api://AzureADTokenExchange", sub)
	require.NoError(t, err)
	_, c2 := verified(t, key, again)
	assert.NotEqual(t, c["jti"], c2["jti"])
}

// TestIssueWorkloadJWTRejectsWerbotAudience: the Werbot API audience and
// audiences equal to or under the public or web URL, in any case and with
// spaces or a trailing "/", and the empty audience get no token.
func TestIssueWorkloadJWTRejectsWerbotAudience(t *testing.T) {
	h := workloadHost(t, signingKey(t))
	_, err := h.IssueWorkloadJWT(t.Context(), "https://other.example.test", "s")
	require.NoError(t, err, "control: a foreign audience is allowed")
	for _, aud := range []string{
		"", "  ", oauth.Audience, " WERBOT-API/ ", testIssuer, testIssuer + "/", strings.ToUpper(testIssuer), testIssuer + "/mcp",
		testIssuer + ":443", strings.TrimSuffix(testWebURL, "/"), testWebURL + "api", " " + testWebURL + " ",
	} {
		token, err := h.IssueWorkloadJWT(t.Context(), aud, "s")
		require.EqualError(t, err, "sdk: audience not allowed", "%q", aud)
		assert.Empty(t, token, "%q", aud)
	}
}

// TestIssueWorkloadJWTSubject: a subject outside ^[a-z0-9][a-z0-9_.:-]{0,127}$
// gets no token.
func TestIssueWorkloadJWTSubject(t *testing.T) {
	h := workloadHost(t, signingKey(t))
	_, err := h.IssueWorkloadJWT(t.Context(), "api://x", "a"+strings.Repeat("b", 127))
	require.NoError(t, err, "control: 128 characters")
	for _, sub := range []string{"", "a b", "../x", "A", "-a", "a/b", "a" + strings.Repeat("b", 128), "a\n"} {
		token, err := h.IssueWorkloadJWT(t.Context(), "api://x", sub)
		require.EqualError(t, err, "sdk: invalid subject", "%q", sub)
		assert.Empty(t, token, "%q", sub)
	}
}

// TestIssueWorkloadJWTNotServed: without the AS key there is no token.
func TestIssueWorkloadJWTNotServed(t *testing.T) {
	token, err := workloadHost(t, nil).IssueWorkloadJWT(t.Context(), "api://AzureADTokenExchange", "s")
	require.EqualError(t, err, "sdk: workload jwt not served")
	assert.Empty(t, token)
}
