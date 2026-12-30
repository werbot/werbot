package tunnel

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// RevokeAppSession revokes the app session of a token hash in the caller's
// pool and tells whether one was live; a failure is Internal, logged
// without the hash; a hash of another length is InvalidArgument.
func TestRevokeAppSessionRPC(t *testing.T) {
	var logs bytes.Buffer
	fa := &fakeApps{revoked: true}
	g, _ := appBench(t, fa, &logs)
	hash := sha256.Sum256([]byte(appToken))

	out, err := g.client.RevokeAppSession(ctx, connect.NewRequest(&gatewayv1.RevokeAppSessionRequest{TokenHash: hash[:]}))
	require.NoError(t, err)
	assert.True(t, out.Msg.GetRevoked())
	assert.Equal(t, appCall{op: "revoke", g: g.Gateway, hash: hash}, fa.last())

	fa.revoked = false
	out, err = g.client.RevokeAppSession(ctx, connect.NewRequest(&gatewayv1.RevokeAppSessionRequest{TokenHash: hash[:]}))
	require.NoError(t, err, "nothing to revoke is no error")
	assert.False(t, out.Msg.GetRevoked())

	fa.err = errors.New("database down")
	_, err = g.client.RevokeAppSession(ctx, connect.NewRequest(&gatewayv1.RevokeAppSessionRequest{TokenHash: hash[:]}))
	wantCode(t, err, connect.CodeInternal, "")
	assert.Contains(t, logs.String(), "database down")
	assert.NotContains(t, logs.String(), string(hash[:]))

	_, err = g.client.RevokeAppSession(ctx, connect.NewRequest(&gatewayv1.RevokeAppSessionRequest{TokenHash: hash[:5]}))
	wantCode(t, err, connect.CodeInvalidArgument, "")
}
