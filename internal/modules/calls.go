package modules

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"connectrpc.com/connect"

	"github.com/werbot/werbot/sdk"
)

// gatewayCallName is the pattern of a gateway call method, "<module>.<name>".
var gatewayCallName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}\.[a-z][a-z0-9_]{0,63}$`)

// maxCallAnswer bounds the answer of a gateway call.
const maxCallAnswer = 1 << 20

var errAnswerTooLarge = errors.New("answer over 1 MiB")

// gatewayCall is a handler of HandleGatewayCall with its module.
type gatewayCall struct {
	m  *module
	fn func(ctx context.Context, gw sdk.GatewayCaller, req []byte) ([]byte, error)
}

// HandleGatewayCall keeps fn for the gateway call method of the module.
func (m *module) HandleGatewayCall(method string, fn func(ctx context.Context, gw sdk.GatewayCaller, req []byte) ([]byte, error)) {
	m.mustInit("HandleGatewayCall")
	if fn == nil {
		panic(`sdk: nil handler for gateway call "` + method + `"`)
	}
	if !strings.HasPrefix(method, m.m.Name+".") || !gatewayCallName.MatchString(method) {
		panic(`sdk: gateway call "` + method + `" must start with "` + m.m.Name + `."`)
	}
	if _, ok := m.host.calls[method]; ok {
		panic(`sdk: gateway call "` + method + `" already registered`)
	}
	if m.host.calls == nil {
		m.host.calls = map[string]gatewayCall{}
	}
	m.host.calls[method] = gatewayCall{m: m, fn: fn}
}

// Call runs the gateway call method of gw with req and counts it by method
// ("unknown" for an unregistered one) and code. A nil Host (a server
// without the module host) knows no call.
func (h *Host) Call(ctx context.Context, gw sdk.GatewayCaller, method string, req []byte) ([]byte, error) {
	if h == nil {
		return nil, unknownCall(method)
	}
	out, err := h.call(ctx, gw, method, req)
	label, code := method, "ok"
	if _, ok := h.calls[method]; !ok {
		label = "unknown"
	}
	if err != nil {
		code = connect.CodeOf(err).String()
	}
	h.cfg.Metrics.Counter("werbot_tunnel_module_calls_total", "Module calls of gateways, by method and code.", "method", label, "code", code).Inc()
	return out, err
}

// call refuses an unknown method (Unimplemented) and a module that is not
// enforced for the organization of gw (PermissionDenied, fn not called),
// passes a *connect.Error of fn as it is and turns any other failure into
// Internal "module call failed"; the log gets the method and the failure,
// never the payload.
func (h *Host) call(ctx context.Context, gw sdk.GatewayCaller, method string, req []byte) ([]byte, error) {
	c, ok := h.calls[method]
	if !ok {
		return nil, unknownCall(method)
	}
	if !c.m.orgGrant(ctx, gw.OrgID).Enforce {
		return nil, connect.NewError(connect.CodePermissionDenied, errNotLicensed)
	}
	out, err := c.run(ctx, gw, req)
	if ce := (*connect.Error)(nil); errors.As(err, &ce) {
		return nil, ce
	}
	if err == nil && len(out) > maxCallAnswer {
		err = errAnswerTooLarge
	}
	if err != nil {
		c.m.logger.ErrorContext(ctx, "module call failed", "method", method, "error", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("module call failed"))
	}
	return out, nil
}

func unknownCall(method string) error {
	return connect.NewError(connect.CodeUnimplemented, fmt.Errorf("unknown module call %s", method))
}

// run is fn with a panic as its error.
func (c gatewayCall) run(ctx context.Context, gw sdk.GatewayCaller, req []byte) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	return c.fn(ctx, gw, req)
}
