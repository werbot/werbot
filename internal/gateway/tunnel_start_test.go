package gateway

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
)

// childTunnel answers StartSession with answer and keeps the last request.
type childTunnel struct {
	gatewayv1connect.UnimplementedTunnelServiceHandler
	answer *gatewayv1.StartSessionResponse
	got    *gatewayv1.StartSessionRequest
}

func (f *childTunnel) StartSession(_ context.Context, r *connect.Request[gatewayv1.StartSessionRequest]) (*connect.Response[gatewayv1.StartSessionResponse], error) {
	f.got = r.Msg
	return connect.NewResponse(f.answer), nil
}

// StartSession names the parent and takes no credential for a child: an answer
// with one comes from a server that ignored the parent. A session without a
// parent still needs one.
func TestTunnelStartChildSession(t *testing.T) {
	f := &childTunnel{}
	c := newAgentTunnel(t, f)
	parent := uuid.New()
	start := func(parent uuid.UUID, cred *gatewayv1.Credential) (started, error) {
		f.answer = &gatewayv1.StartSessionResponse{SessionId: testSessionID.String(), Credential: cred, RequiredModules: []string{"m"}}
		return c.StartSession(t.Context(), testUserID, uuid.New(), netip.MustParseAddr("192.0.2.7"), KindExec, "a/b/c", "id", nil, nil,
			startArgs{Front: "https", Transport: "ws", ParentID: parent})
	}
	cred := &gatewayv1.Credential{Kind: "password", Value: []byte("pw")}

	st, err := start(uuid.Nil, cred)
	require.NoError(t, err)
	require.Equal(t, []byte("pw"), st.Secret.Value, "positive control: a session of its own")
	assert.Empty(t, f.got.GetParentSessionId())
	_, err = start(uuid.Nil, nil)
	require.ErrorContains(t, err, "no credential")

	st, err = start(parent, nil)
	require.NoError(t, err)
	assert.Equal(t, started{ID: testSessionID, Required: []string{"m"}}, st)
	assert.Equal(t, [3]string{parent.String(), "https", "ws"}, [3]string{f.got.GetParentSessionId(), f.got.GetFront(), f.got.GetTransport()})
	st, err = start(parent, cred)
	require.ErrorIs(t, err, ErrChildUnsupported)
	assert.Empty(t, st)
}

// TestTunnelStartChildAccessEnd: a child in a session of support ends with the
// support access, like the parent.
func TestTunnelStartChildAccessEnd(t *testing.T) {
	f := &childTunnel{answer: &gatewayv1.StartSessionResponse{SessionId: testSessionID.String(), AccessLeft: durationpb.New(time.Hour)}}
	before := time.Now()
	st, err := newAgentTunnel(t, f).StartSession(t.Context(), testUserID, uuid.New(), netip.MustParseAddr("192.0.2.7"), KindExec,
		"a/b/c", "id", nil, nil, startArgs{ParentID: uuid.New()})
	require.NoError(t, err)
	assert.WithinRange(t, st.AccessEnds, before.Add(time.Hour), time.Now().Add(time.Hour))
}
