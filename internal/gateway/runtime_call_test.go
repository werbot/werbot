package gateway

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// callTunnel answers ModuleCall with "pong:" and the payload, or err, and
// keeps the request.
type callTunnel struct {
	gatewayv1connect.UnimplementedTunnelServiceHandler
	req *gatewayv1.ModuleCallRequest
	err error
}

func (f *callTunnel) ModuleCall(_ context.Context, r *connect.Request[gatewayv1.ModuleCallRequest]) (*connect.Response[gatewayv1.ModuleCallResponse], error) {
	f.req = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&gatewayv1.ModuleCallResponse{Payload: append([]byte("pong:"), r.Msg.GetPayload()...)}), nil
}

// TestRuntimeCall: Call sends the method and payload over the bound tunnel
// and returns the answer; a server error comes back as its connect error.
func TestRuntimeCall(t *testing.T) {
	f := &callTunnel{}
	tc := newWriteTunnel(t, f)
	tc.connected.Store(true)
	rt := NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	rt.bind(tc)

	out, err := rt.Call(t.Context(), "dyncreds.ping", []byte("x"))
	require.NoError(t, err)
	require.Equal(t, "pong:x", string(out))
	require.True(t, proto.Equal(&gatewayv1.ModuleCallRequest{Method: "dyncreds.ping", Payload: []byte("x")}, f.req))

	f.err = connect.NewError(connect.CodePermissionDenied, errors.New("feature not licensed"))
	_, err = rt.Call(t.Context(), "dyncreds.ping", nil)
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
}

// TestRuntimeCallNotReady: without a Runtime, a bound tunnel or a connected
// one, Call is ErrNotReady and sends nothing.
func TestRuntimeCallNotReady(t *testing.T) {
	_, err := (*Runtime)(nil).Call(t.Context(), "dyncreds.ping", nil)
	require.ErrorIs(t, err, ErrNotReady)
	rt := NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	_, err = rt.Call(t.Context(), "dyncreds.ping", nil)
	require.ErrorIs(t, err, ErrNotReady, "no tunnel bound")

	f := &callTunnel{}
	tc := newWriteTunnel(t, f)
	rt.bind(tc)
	_, err = rt.Call(t.Context(), "dyncreds.ping", nil)
	require.ErrorIs(t, err, ErrNotReady, "tunnel down")
	require.Nil(t, f.req, "nothing sent")
	tc.connected.Store(true)
	_, err = rt.Call(t.Context(), "dyncreds.ping", nil)
	require.NoError(t, err, "positive control: connected")
}
