package gateway

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// TestResolveKeepsUsername: the login name of a credential the server hands
// out survives secretOf and the resolution of its reference (resolve,
// resolveAll); a value keeps it as it is; logs show neither.
func TestResolveKeepsUsername(t *testing.T) {
	const user = "wb_admin"
	val := secretOf(&gatewayv1.Credential{Kind: "password", Value: []byte(valueMarker), Username: user})
	require.Equal(t, Secret{Kind: "password", Value: []byte(valueMarker), Username: user}, val)
	ref := secretOf(&gatewayv1.Credential{Kind: "password", Ref: testRef, Username: user})
	require.Equal(t, Secret{Kind: "password", ref: testRef, Username: user}, ref)

	p := newPipeline(&fakeControl{connected: true}, Config{}, slog.New(slog.DiscardHandler))
	t.Cleanup(p.stopNow)
	withStore(t, p, valueMarker)
	got, err := p.resolve(t.Context(), nil, val)
	require.NoError(t, err)
	require.Equal(t, val, got, "a value is returned as it is")
	got, err = p.resolve(t.Context(), nil, ref)
	require.NoError(t, err)
	require.Equal(t, val, got, "a resolved reference keeps the username")

	all, failed, err := p.resolveAll(t.Context(), []Secret{ref, val})
	require.NoError(t, err)
	require.Equal(t, -1, failed)
	require.Equal(t, []Secret{val, val}, all)

	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("session", "secret", got)
	require.NotContains(t, buf.String(), valueMarker)
	require.NotContains(t, buf.String(), user)
}
