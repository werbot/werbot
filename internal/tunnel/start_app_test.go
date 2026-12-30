package tunnel

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// An http session from the https front reaches Sessions.Start with its app
// session; one without app_session_id has none; a malformed one is refused.
func TestStartSessionAppSessionID(t *testing.T) {
	b := newBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	b.f.with(func(f *fake) { f.owned, f.ownedType = true, "http" })
	app := uuid.New()
	start := func(appID string) error {
		_, err := g.client.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: uuid.NewString(),
			ResourceId: uuid.NewString(), ClientIp: "10.1.2.3", Kind: "http", Front: "https", AppSessionId: appID}))
		return err
	}
	require.NoError(t, start(app.String()))
	require.NoError(t, start(""))
	wantCode(t, start("not-a-uuid"), connect.CodeInvalidArgument, "")
	b.f.with(func(f *fake) {
		require.Len(t, f.starts, 2)
		assert.Equal(t, "http", f.starts[0].Kind)
		assert.Equal(t, "https", f.starts[0].Front)
		require.NotNil(t, f.starts[0].AppSessionID)
		assert.Equal(t, app, *f.starts[0].AppSessionID)
		assert.Nil(t, f.starts[1].AppSessionID)
	})
}

// EndSession takes "logout" (a user logged out of an application); an
// unknown reason is still InvalidArgument.
func TestEndSessionLogoutReason(t *testing.T) {
	b := newBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	id := uuid.New()
	_, err := g.client.EndSession(ctx, connect.NewRequest(&gatewayv1.EndSessionRequest{SessionId: id.String(), Reason: "logout"}))
	require.NoError(t, err)
	_, err = g.client.EndSession(ctx, connect.NewRequest(&gatewayv1.EndSessionRequest{SessionId: id.String(), Reason: "signed_out"}))
	wantCode(t, err, connect.CodeInvalidArgument, "")
	b.f.with(func(f *fake) {
		require.NotEmpty(t, f.ends)
		assert.Equal(t, "logout", f.ends[len(f.ends)-1].reason)
	})
}
