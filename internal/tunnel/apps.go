package tunnel

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// Apps opens and checks the app sessions of the https front and serves the
// apps certificate of a pool. Every call is for the caller's pool.
type Apps interface {
	// RedeemCode spends a login code with its state for resourceID and
	// returns the new app session and its token.
	RedeemCode(ctx context.Context, gw Gateway, resourceID uuid.UUID, code, state string) (AppRef, string, error)
	// RedeemToken returns the app session of an access token (Werbot-Token).
	RedeemToken(ctx context.Context, gw Gateway, resourceID uuid.UUID, raw string) (AppRef, error)
	// Check returns the live app session of a token hash with its user.
	Check(ctx context.Context, gw Gateway, tokenHash [32]byte) (AppRef, error)
	// Revoke revokes the app session of a token hash (logout) and reports
	// whether one was live; none is no error.
	Revoke(ctx context.Context, gw Gateway, tokenHash [32]byte) (bool, error)
	// TLS returns the wildcard certificate, its key and the apps domain.
	TLS(ctx context.Context, gw Gateway) (certPEM, keyPEM []byte, domain string, err error)
}

// AppRef is an app session: its user (set by Check, with the agent run of an
// agent's token), the binding of its MFA ("web:<user_session>" or
// "cli:<cli_session>"), the CLI session it came from (nil: a browser session)
// and when it ends.
type AppRef struct {
	ID, ResourceID uuid.UUID
	User           User
	Binding        string
	CLISessionID   *uuid.UUID
	ExpiresAt      time.Time
}

var (
	errAppsOff        = connect.NewError(connect.CodeUnimplemented, errors.New("apps are not served"))
	errAppRefused     = connect.NewError(connect.CodePermissionDenied, errors.New("app login refused"))
	errNoAppSession   = connect.NewError(connect.CodeNotFound, errors.New("app session not found"))
	errAppTokenLength = invalid("token_hash")
)

// RedeemAppCode opens an app session of a resource of the caller's pool
// from a login code with its state, or from an access token. Any refusal is
// PermissionDenied, a server that could not read it Unavailable; the code, the
// state and the tokens are never logged.
func (h *Handler) RedeemAppCode(ctx context.Context, req *connect.Request[gatewayv1.RedeemAppCodeRequest]) (*connect.Response[gatewayv1.RedeemAppCodeResponse], error) {
	g, err := h.appsCaller(ctx)
	if err != nil {
		return nil, err
	}
	resourceID, err := parseID(req.Msg.GetResourceId(), "resource_id")
	if err != nil {
		return nil, err
	}
	ip, err := parseIP(req.Msg.GetClientIp())
	if err != nil {
		return nil, err
	}
	var ref AppRef
	var token string
	err = h.readingApp(ctx, g.OrgID, appLogins(g.OrgID), ip, func(ctx context.Context) (err error) {
		ref, token, err = h.redeem(ctx, g, resourceID, req.Msg)
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&gatewayv1.RedeemAppCodeResponse{SessionId: ref.ID.String(), Token: token,
		ExpiresAt: timestamppb.New(ref.ExpiresAt)}), nil
}

// redeem is RedeemAppCode of m in its place.
func (h *Handler) redeem(ctx context.Context, g Gateway, resourceID uuid.UUID, m *gatewayv1.RedeemAppCodeRequest) (ref AppRef, token string, err error) {
	switch by := m.GetBy().(type) {
	case *gatewayv1.RedeemAppCodeRequest_Code:
		ref, token, err = h.d.Apps.RedeemCode(ctx, g, resourceID, by.Code, m.GetState())
	case *gatewayv1.RedeemAppCodeRequest_AccessToken:
		ref, err = h.d.Apps.RedeemToken(ctx, g, resourceID, by.AccessToken)
	default:
		return AppRef{}, "", invalid("by")
	}
	if err != nil {
		return AppRef{}, "", h.appErr(ctx, "redeem app code", err, errAppRefused)
	}
	return ref, token, nil
}

// CheckAppSession resolves a live app session of the caller's pool by the
// SHA-256 of its token, with its user as AuthenticateUser answers; anything
// else is NotFound, and Unavailable, which ends no session, when the server
// could not read it.
func (h *Handler) CheckAppSession(ctx context.Context, req *connect.Request[gatewayv1.CheckAppSessionRequest]) (*connect.Response[gatewayv1.CheckAppSessionResponse], error) {
	g, err := h.appsCaller(ctx)
	if err != nil {
		return nil, err
	}
	var hash [32]byte
	if copy(hash[:], req.Msg.GetTokenHash()) != len(hash) {
		return nil, errAppTokenLength
	}
	ip, err := parseIP(req.Msg.GetClientIp())
	if err != nil {
		return nil, err
	}
	var res *gatewayv1.CheckAppSessionResponse
	err = h.readingApp(ctx, g.OrgID, appSession(g.OrgID, hash), ip, func(ctx context.Context) (err error) {
		res, err = h.checkApp(ctx, g, hash, ip)
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// checkApp is CheckAppSession of the token hash in its place.
func (h *Handler) checkApp(ctx context.Context, g Gateway, hash [32]byte, ip netip.Addr) (*gatewayv1.CheckAppSessionResponse, error) {
	at, err := h.d.Sessions.Now(ctx) // read first, as AuthenticateUser does
	if err != nil {
		return nil, h.failSignIn(ctx, "authentication time", err)
	}
	ref, err := h.d.Apps.Check(ctx, g, hash)
	if err != nil {
		return nil, h.appErr(ctx, "check app session", err, errNoAppSession)
	}
	user := userAnswer(ref.User, h.d.Country(ip), at)
	if err := h.setMFAAge(ctx, g, ref.User, ref.Binding, user); err != nil {
		return nil, h.failSignIn(ctx, "mfa age", err)
	}
	return &gatewayv1.CheckAppSessionResponse{SessionId: ref.ID.String(), User: user,
		ResourceId: ref.ResourceID.String(), ExpiresAt: timestamppb.New(ref.ExpiresAt), CliSessionId: rpcid.String(ref.CLISessionID)}, nil
}

// RevokeAppSession revokes the app session of a token hash in the caller's
// pool (logout); idempotent. The hash is never logged.
func (h *Handler) RevokeAppSession(ctx context.Context, req *connect.Request[gatewayv1.RevokeAppSessionRequest]) (*connect.Response[gatewayv1.RevokeAppSessionResponse], error) {
	g, err := h.appsCaller(ctx)
	if err != nil {
		return nil, err
	}
	var hash [32]byte
	if copy(hash[:], req.Msg.GetTokenHash()) != len(hash) {
		return nil, errAppTokenLength
	}
	revoked, err := h.d.Apps.Revoke(ctx, g, hash)
	if err != nil {
		return nil, h.fail(ctx, "revoke app session", err)
	}
	return connect.NewResponse(&gatewayv1.RevokeAppSessionResponse{Revoked: revoked}), nil
}

// GetGatewayTLSCert returns the apps domain, certificate and key of the
// caller's pool, and the web URL; only the pool's own instances get them.
func (h *Handler) GetGatewayTLSCert(ctx context.Context, _ *connect.Request[gatewayv1.GetGatewayTLSCertRequest]) (*connect.Response[gatewayv1.GetGatewayTLSCertResponse], error) {
	g, err := h.appsCaller(ctx)
	if err != nil {
		return nil, err
	}
	certPEM, keyPEM, domain, err := h.d.Apps.TLS(ctx, g)
	if err != nil {
		return nil, h.fail(ctx, "apps certificate", err)
	}
	return connect.NewResponse(&gatewayv1.GetGatewayTLSCertResponse{CertPem: string(certPEM), KeyPem: string(keyPEM),
		Domain: domain, WebUrl: h.d.WebURL}), nil
}

// appsCaller is the caller of an app call; Unimplemented without Apps.
func (h *Handler) appsCaller(ctx context.Context) (Gateway, error) {
	g, err := caller(ctx)
	if err == nil && h.d.Apps == nil {
		err = errAppsOff
	}
	return g, err
}

// appErr is refusal for a domain error of op; an op that failed or was
// canceled refuses nothing: failSignIn.
func (h *Handler) appErr(ctx context.Context, op string, err, refusal error) error {
	switch ce := h.failSignIn(ctx, op, err); connect.CodeOf(ce) {
	case connect.CodeUnavailable, connect.CodeCanceled:
		return ce
	}
	return refusal
}
