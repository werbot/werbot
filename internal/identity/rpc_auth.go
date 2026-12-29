package identity

import (
	"context"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// GetSetupState is public: the UI shows the setup page until the installation is set
// up, and on the login page of one without accounts what an operator has to do. In a
// cloud the login page also looks for the sign-up.
func (h *Handler) GetSetupState(ctx context.Context, _ *connect.Request[werbotv1.GetSetupStateRequest]) (*connect.Response[werbotv1.GetSetupStateResponse], error) {
	needs, noAccounts, err := h.svc.SetupState(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.GetSetupStateResponse{NeedsSetup: needs, NoAccounts: noAccounts, Cloud: h.svc.cfg.PlanLimits.Cloud()}), nil
}

// SetupInputOf is the setup that m asks for.
func SetupInputOf(m *werbotv1.SetupRequest) SetupInput {
	return SetupInput{Email: m.GetEmail(), Login: m.GetLogin(), Name: m.GetName(), Password: m.GetPassword(), OrganizationName: m.GetOrganizationName()}
}

// Setup is public: it creates the first owner and signs them in.
func (h *Handler) Setup(ctx context.Context, req *connect.Request[werbotv1.SetupRequest]) (*connect.Response[werbotv1.SetupResponse], error) {
	token, err := h.svc.Setup(ctx, SetupInputOf(req.Msg), req.Header().Get("User-Agent"))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := connect.NewResponse(&werbotv1.SetupResponse{})
	res.Header().Add("Set-Cookie", h.sessionCookie(token, sessionMaxAge))
	return res, nil
}

// Login is public: it sets the session cookie, or, for a user with a second
// factor, answers the mfa_token and the methods for CompleteMFA.
func (h *Handler) Login(ctx context.Context, req *connect.Request[werbotv1.LoginRequest]) (*connect.Response[werbotv1.LoginResponse], error) {
	r, err := h.svc.Login(ctx, req.Msg.GetEmail(), req.Msg.GetPassword(), req.Header().Get("User-Agent"))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := connect.NewResponse(&werbotv1.LoginResponse{
		MfaRequired: r.MFAToken != "", MfaToken: r.MFAToken, Methods: r.Methods, WebauthnOptions: r.WebAuthnOptions,
	})
	if r.Token != "" {
		res.Header().Add("Set-Cookie", h.sessionCookie(r.Token, sessionMaxAge))
	}
	return res, nil
}

// CompleteMFA is public: the mfa_token is the credential. It sets the session cookie.
func (h *Handler) CompleteMFA(ctx context.Context, req *connect.Request[werbotv1.CompleteMFARequest]) (*connect.Response[werbotv1.CompleteMFAResponse], error) {
	m := req.Msg
	proof := MFAProof{TOTP: m.GetTotpCode(), RecoveryCode: m.GetRecoveryCode(), Assertion: m.GetWebauthnAssertion()}
	token, err := h.svc.CompleteMFA(ctx, m.GetMfaToken(), proof, req.Header().Get("User-Agent"))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := connect.NewResponse(&werbotv1.CompleteMFAResponse{})
	res.Header().Add("Set-Cookie", h.sessionCookie(token, sessionMaxAge))
	return res, nil
}

// Logout deletes the session and the cookie.
func (h *Handler) Logout(ctx context.Context, _ *connect.Request[werbotv1.LogoutRequest]) (*connect.Response[werbotv1.LogoutResponse], error) {
	if _, err := principal.Require(ctx); err != nil {
		return nil, apperr.ToConnect(err)
	}
	if err := h.svc.Logout(ctx); err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := connect.NewResponse(&werbotv1.LogoutResponse{})
	res.Header().Add("Set-Cookie", h.sessionCookie("", -1))
	return res, nil
}

// GetSession returns the caller's user, organization with its state and the support
// accesses to it, role and instance admin flag.
func (h *Handler) GetSession(ctx context.Context, _ *connect.Request[werbotv1.GetSessionRequest]) (*connect.Response[werbotv1.GetSessionResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	info, err := h.svc.CurrentSession(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.GetSessionResponse{
		User:                  userToProto(info.User),
		Organization:          &werbotv1.Organization{Id: info.OrgID.String(), Name: info.OrgName, ParentId: rpcid.String(info.ParentID)},
		Role:                  roleToProto(info.Role),
		MfaEnrollmentRequired: EnrollmentRequired(ctx),
		InstanceAdmin:         p.InstanceAdmin,
		OrganizationState:     info.OrgState,
	}
	if info.PurgeAfter != nil {
		res.OrganizationPurgeAfter = timestamppb.New(*info.PurgeAfter)
	}
	for _, a := range info.Support {
		res.SupportAccess = append(res.SupportAccess, &werbotv1.SupportAccessInfo{RequestId: a.RequestID.String(),
			ExpiresAt: timestamppb.New(a.ExpiresAt), User: a.User, Emergency: a.Emergency, MspName: a.MSPName})
	}
	return connect.NewResponse(res), nil
}

// RequestPasswordReset is public and answers the same for known and unknown emails.
func (h *Handler) RequestPasswordReset(ctx context.Context, req *connect.Request[werbotv1.RequestPasswordResetRequest]) (*connect.Response[werbotv1.RequestPasswordResetResponse], error) {
	if err := h.svc.RequestPasswordReset(ctx, req.Msg.GetEmail()); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.RequestPasswordResetResponse{}), nil
}

// ResetPassword is public: the one-time token is the credential.
func (h *Handler) ResetPassword(ctx context.Context, req *connect.Request[werbotv1.ResetPasswordRequest]) (*connect.Response[werbotv1.ResetPasswordResponse], error) {
	if err := h.svc.ResetPassword(ctx, req.Msg.GetToken(), req.Msg.GetNewPassword()); err != nil {
		return nil, apperr.Busy(err)
	}
	return connect.NewResponse(&werbotv1.ResetPasswordResponse{}), nil
}

// ConfirmEmailChange is public: the one-time token is the credential.
func (h *Handler) ConfirmEmailChange(ctx context.Context, req *connect.Request[werbotv1.ConfirmEmailChangeRequest]) (*connect.Response[werbotv1.ConfirmEmailChangeResponse], error) {
	if err := h.svc.ConfirmEmailChange(ctx, req.Msg.GetToken()); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.ConfirmEmailChangeResponse{}), nil
}

// BeginStepUp starts a step-up of the caller's session or CLI token.
func (h *Handler) BeginStepUp(ctx context.Context, _ *connect.Request[werbotv1.BeginStepUpRequest]) (*connect.Response[werbotv1.BeginStepUpResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	su, err := h.svc.BeginStepUp(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.BeginStepUpResponse{
		Methods: su.Methods, WebauthnOptions: su.WebAuthnOptions, Url: su.URL, Code: su.Code,
	}), nil
}

// CompleteStepUp records a fresh second factor of the caller's session or CLI token.
func (h *Handler) CompleteStepUp(ctx context.Context, req *connect.Request[werbotv1.CompleteStepUpRequest]) (*connect.Response[werbotv1.CompleteStepUpResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	proof := MFAProof{TOTP: req.Msg.GetTotpCode(), Assertion: req.Msg.GetWebauthnAssertion()}
	if err := h.svc.CompleteStepUp(ctx, p, proof); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.CompleteStepUpResponse{}), nil
}

// StartLogin is public and answers the same for known and unknown emails: the
// ways to sign in depend on the domain of the email.
func (h *Handler) StartLogin(ctx context.Context, req *connect.Request[werbotv1.StartLoginRequest]) (*connect.Response[werbotv1.StartLoginResponse], error) {
	methods, err := h.svc.StartLogin(ctx, req.Msg.GetEmail())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.StartLoginResponse{Methods: methodsToProto(methods)}), nil
}

func methodsToProto(methods []LoginMethod) []*werbotv1.LoginMethod {
	out := make([]*werbotv1.LoginMethod, 0, len(methods))
	for _, m := range methods {
		p := &werbotv1.LoginMethod{Kind: m.Kind, Name: m.Name, IdpKind: m.IdPKind, Password: m.Password}
		if m.IdPID != uuid.Nil {
			p.IdpId = m.IdPID.String()
		}
		out = append(out, p)
	}
	return out
}

// ListIdentityProviders is public: the enabled providers, OIDC and those of
// the licensed module connectors, of the caller's organization, or without a
// session of the only one.
func (h *Handler) ListIdentityProviders(ctx context.Context, _ *connect.Request[werbotv1.AuthServiceListIdentityProvidersRequest]) (*connect.Response[werbotv1.AuthServiceListIdentityProvidersResponse], error) {
	idps, err := h.svc.LoginProviders(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.AuthServiceListIdentityProvidersResponse{}
	for _, p := range idps {
		res.Providers = append(res.Providers, &werbotv1.IdentityProviderRef{Id: p.IdPID.String(), Name: p.Name, Kind: p.IdPKind, Password: p.Password})
	}
	return connect.NewResponse(res), nil
}

// ListMyOrganizations lists the organizations the caller may open.
func (h *Handler) ListMyOrganizations(ctx context.Context, _ *connect.Request[werbotv1.ListMyOrganizationsRequest]) (*connect.Response[werbotv1.ListMyOrganizationsResponse], error) {
	mine, err := h.svc.ListMyOrganizations(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ListMyOrganizationsResponse{CanCreateOrganization: mine.CanCreate, Restricted: mine.Restricted}
	for _, o := range mine.Organizations {
		res.Organizations = append(res.Organizations, &werbotv1.MyOrganization{
			Id: o.ID.String(), Name: o.Name, Role: roleToProto(o.Role), State: o.State,
			ParentId: rpcid.String(o.ParentID), SsoMethods: methodsToProto(o.SSOMethods),
		})
	}
	return connect.NewResponse(res), nil
}

// SwitchOrganization sets the cookie of the new session, as Login does; the
// current organization keeps the session and the cookie.
func (h *Handler) SwitchOrganization(ctx context.Context, req *connect.Request[werbotv1.SwitchOrganizationRequest]) (*connect.Response[werbotv1.SwitchOrganizationResponse], error) {
	if _, err := principal.Require(ctx); err != nil {
		return nil, apperr.ToConnect(err)
	}
	id, err := parseID(req.Msg.GetOrgId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	token, err := h.svc.SwitchOrganization(ctx, id, req.Header().Get("User-Agent"))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := connect.NewResponse(&werbotv1.SwitchOrganizationResponse{})
	if token != "" {
		res.Header().Add("Set-Cookie", h.sessionCookie(token, sessionMaxAge))
	}
	return res, nil
}
