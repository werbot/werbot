package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// MCPTools pins the tools of mcp resources.
type MCPTools interface {
	// ReportMCPTools pins tools of resourceID, which must be an mcp resource
	// of pool gatewayID in orgID (else apperr.ErrPermissionDenied), and
	// returns the pins of the reported tools; support marks the events of
	// changed ones (Sessions.SessionSupport).
	ReportMCPTools(ctx context.Context, orgID, gatewayID, resourceID uuid.UUID, tools []*gatewayv1.MCPTool, support *uuid.UUID) ([]*gatewayv1.MCPToolPin, error)
}

// CredentialRefresher renews the upstream credential of an open mcp session.
type CredentialRefresher interface {
	// RefreshCredential returns a new credential of session sessionID, which
	// must be an open session of gw's instance (else apperr.ErrPermissionDenied
	// or apperr.ErrFailedPrecondition), and when it expires.
	RefreshCredential(ctx context.Context, gw Gateway, sessionID uuid.UUID) (Secret, time.Time, error)
}

// ReportMCPTools pins the tools an mcp resource of the caller's pool lists:
// a new tool is approved, a changed one blocked. The request rules bound the
// tools; the input schema of each must also be a JSON object.
func (h *Handler) ReportMCPTools(ctx context.Context, req *connect.Request[gatewayv1.ReportMCPToolsRequest]) (*connect.Response[gatewayv1.ReportMCPToolsResponse], error) {
	g, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if h.d.MCPTools == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("mcp tool pins are not served"))
	}
	resourceID, err := parseID(req.Msg.GetResourceId(), "resource_id")
	if err != nil {
		return nil, err
	}
	for _, t := range req.Msg.GetTools() {
		if !jsonObject(t.GetInputSchemaJson()) {
			return nil, invalid("input_schema_json")
		}
	}
	support, err := h.supportOf(ctx, g, resourceID, req.Msg.GetSessionId())
	if err != nil {
		return nil, err
	}
	pins, err := h.d.MCPTools.ReportMCPTools(ctx, g.OrgID, g.ID, resourceID, req.Msg.GetTools(), support)
	if err != nil {
		return nil, h.fail(ctx, "report mcp tools", err)
	}
	return connect.NewResponse(&gatewayv1.ReportMCPToolsResponse{Pins: pins}), nil
}

// jsonObject reports whether s is a JSON object.
func jsonObject(s string) bool {
	var m map[string]json.RawMessage
	return json.Unmarshal([]byte(s), &m) == nil && m != nil
}

// RefreshCredential returns a new upstream credential (an OAuth access token
// or an assertion) of an open mcp session of the caller's instance; the
// refresher checks the session.
func (h *Handler) RefreshCredential(ctx context.Context, req *connect.Request[gatewayv1.RefreshCredentialRequest]) (*connect.Response[gatewayv1.RefreshCredentialResponse], error) {
	g, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if h.d.Refresh == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("credential refresh is not served"))
	}
	sessionID, err := parseID(req.Msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, err
	}
	sec, exp, err := h.d.Refresh.RefreshCredential(ctx, g, sessionID)
	if err != nil {
		return nil, h.fail(ctx, "refresh credential", err)
	}
	res := &gatewayv1.RefreshCredentialResponse{Credential: credentialOf(sec)}
	if !exp.IsZero() {
		res.ExpiresAt = timestamppb.New(exp)
	}
	return connect.NewResponse(res), nil
}
