package tunnel

import (
	"context"

	"connectrpc.com/connect"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// GetWriteCredential returns the primary credential for one approved write of
// an open agent session of the caller; the server checks the binding.
func (h *Handler) GetWriteCredential(ctx context.Context, req *connect.Request[gatewayv1.GetWriteCredentialRequest]) (*connect.Response[gatewayv1.GetWriteCredentialResponse], error) {
	g, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	sessionID, err := parseID(req.Msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, err
	}
	approvalID, err := parseID(req.Msg.GetApprovalId(), "approval_id")
	if err != nil {
		return nil, err
	}
	sec, err := h.d.Credentials.WriteCredential(ctx, g, sessionID, approvalID, req.Msg.GetOpSha256())
	if err != nil {
		return nil, h.fail(ctx, "write credential", err)
	}
	return connect.NewResponse(&gatewayv1.GetWriteCredentialResponse{Credential: credentialOf(sec)}), nil
}

// GetProbeCredential returns the agent_readonly credential (or the primary
// one of a type with connector.Type ReadonlyPrimary) of a resource of the
// caller's pool with its check version; no audit, as a heartbeat.
func (h *Handler) GetProbeCredential(ctx context.Context, req *connect.Request[gatewayv1.GetProbeCredentialRequest]) (*connect.Response[gatewayv1.GetProbeCredentialResponse], error) {
	g, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	resourceID, err := parseID(req.Msg.GetResourceId(), "resource_id")
	if err != nil {
		return nil, err
	}
	// the request validation allows only these two slots; Credentials refuses
	// primary for a type without ReadonlyPrimary (Ruling G1)
	sec, version, err := h.d.Credentials.ProbeCredential(ctx, g, resourceID, req.Msg.GetConfigVersion(), req.Msg.GetSlot())
	if err != nil {
		return nil, h.fail(ctx, "probe credential", err)
	}
	return connect.NewResponse(&gatewayv1.GetProbeCredentialResponse{Credential: credentialOf(sec), Version: version}), nil
}

// Secret is a revealed resource credential.
type Secret struct {
	Kind     string
	Value    []byte
	Ref      string // a vault:// reference the gateway resolves; Value is then empty
	Username string // the login name of the admin slot; "" elsewhere
}

func credentialOf(s Secret) *gatewayv1.Credential {
	return &gatewayv1.Credential{Kind: s.Kind, Value: s.Value, Ref: s.Ref, Username: s.Username}
}
