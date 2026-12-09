package gateway

import (
	"context"

	"connectrpc.com/connect"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// ModuleCall calls the server handler of a module's method with req.
func (c *tunnelClient) ModuleCall(ctx context.Context, method string, req []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.ModuleCall(ctx, connect.NewRequest(&gatewayv1.ModuleCallRequest{Method: method, Payload: req}))
	if err != nil {
		return nil, err
	}
	return resp.Msg.GetPayload(), nil
}

// bind makes c the tunnel of rt's calls.
func (rt *Runtime) bind(c *tunnelClient) {
	if rt != nil {
		rt.calls.Store(c)
	}
}

// Call is GatewayHost.Call: the server handler of method answers req.
// Without a connected tunnel (or Runtime) it is ErrNotReady.
func (rt *Runtime) Call(ctx context.Context, method string, req []byte) ([]byte, error) {
	if rt == nil {
		return nil, ErrNotReady
	}
	c := rt.calls.Load()
	if c == nil || !c.Connected() {
		return nil, ErrNotReady
	}
	return c.ModuleCall(ctx, method, req)
}
