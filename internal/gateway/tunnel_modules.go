package gateway

import (
	"context"
	"fmt"

	"connectrpc.com/connect"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/recorder"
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

// maxReport bounds the payload of a report, as the server bounds a ModuleCall.
const maxReport = 1 << 20

// reportSink is the spool behind Runtime.Report and the size it may reach.
type reportSink struct {
	sp    *recorder.Spool
	limit int64
}

// bindReports makes sp, capped at limit bytes (SpoolMax), the store of rt's reports.
func (rt *Runtime) bindReports(sp *recorder.Spool, limit int64) {
	if rt != nil {
		rt.reports.Store(&reportSink{sp: sp, limit: limit})
	}
}

// Report is GatewayHost.Report: method(req) is stored in the spool, which
// delivers it in order through ModuleCall, retrying until the server takes
// or refuses it, across restarts. Without a spool (or Runtime) it is
// ErrNotReady, with the spool at SpoolMax ErrSpoolMax, over 1 MiB
// InvalidArgument; a disk error comes back as it is. Nothing is stored on
// an error.
func (rt *Runtime) Report(_ context.Context, method string, req []byte) error {
	if rt == nil {
		return ErrNotReady
	}
	if len(req) > maxReport {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("report payload over %d bytes", maxReport))
	}
	r := rt.reports.Load()
	switch {
	case r == nil:
		return ErrNotReady
	case r.sp.Total() >= r.limit:
		return ErrSpoolMax
	}
	return r.sp.Report(method, req)
}
