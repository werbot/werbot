package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"testing/fstest"

	"connectrpc.com/connect"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestWorkloadJWTNotAcceptedByWerbot: a module's workload JWT is signed by
// the AS key of the server (its JWKS verifies it) with the public URL as
// iss, the public and web URLs are refused audiences, and the token is no
// Werbot access token: the Connect API answers Unauthenticated and /mcp 401.
func TestWorkloadJWTNotAcceptedByWerbot(t *testing.T) {
	pool, _ := dbtest.New(t)
	var host sdk.Host
	mods := []sdk.Module{{Name: "jwttest", Init: func(_ context.Context, h sdk.Host) error { host = h; return nil }}}
	cfg := config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true, PublicURL: "http://api.werbot.test", WebURL: "http://ui.werbot.test"}
	startServe(t, cfg, pool, mods, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	base := "http://" + cfg.HTTPAddr

	token, err := host.IssueWorkloadJWT(t.Context(), "api://AzureADTokenExchange", "audit_sink:x")
	require.NoError(t, err)
	res, err := http.Get(base + "/oauth/keys") //nolint:noctx // loopback test server
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	var set jose.JSONWebKeySet
	require.NoError(t, json.NewDecoder(res.Body).Decode(&set))
	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
	require.NoError(t, err)
	keys := set.Key(jws.Signatures[0].Header.KeyID)
	require.Len(t, keys, 1)
	payload, err := jws.Verify(keys[0])
	require.NoError(t, err, "control: the JWKS of the server verifies the token")
	var claims map[string]any
	require.NoError(t, json.Unmarshal(payload, &claims))
	assert.Equal(t, cfg.PublicURL, claims["iss"], "the issuer is WERBOT_PUBLIC_URL")
	for _, aud := range []string{cfg.PublicURL, cfg.PublicURL + "/mcp", cfg.WebURL} {
		_, err := host.IssueWorkloadJWT(t.Context(), aud, "audit_sink:x")
		assert.EqualError(t, err, "sdk: audience not allowed", aud)
	}

	hc := &http.Client{Transport: bearerTransport(token)}
	_, err = werbotv1connect.NewResourceServiceClient(hc, base).
		ListAccessibleResources(t.Context(), connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	code, _ := mcpPost(t, hc, base)
	assert.Equal(t, http.StatusUnauthorized, code)
}
