package tunnel

import (
	"context"
	"fmt"

	"connectrpc.com/connect"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// ModuleCalls runs the handler a server module registered for a gateway
// call. Its errors are connect errors: Unimplemented for an unknown method,
// PermissionDenied for a module that is not enforced, the module's own, or
// Internal.
type ModuleCalls interface {
	Call(ctx context.Context, gw Gateway, method string, req []byte) ([]byte, error)
}

// ModuleCall runs a module's gateway call for the caller instance.
func (h *Handler) ModuleCall(ctx context.Context, req *connect.Request[gatewayv1.ModuleCallRequest]) (*connect.Response[gatewayv1.ModuleCallResponse], error) {
	g, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	method := req.Msg.GetMethod()
	if h.d.ModuleCalls == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("unknown module call %s", method))
	}
	out, err := h.d.ModuleCalls.Call(ctx, g, method, req.Msg.GetPayload())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&gatewayv1.ModuleCallResponse{Payload: out}), nil
}
