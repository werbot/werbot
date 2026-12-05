package identity

import (
	"context"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// LoginExternal is public: it checks login and password at a form identity
// provider and answers as Login (the session cookie, or the mfa_token and
// the methods for CompleteMFA).
func (h *Handler) LoginExternal(ctx context.Context, req *connect.Request[werbotv1.LoginExternalRequest]) (*connect.Response[werbotv1.LoginExternalResponse], error) {
	m := req.Msg
	idpID, err := uuid.Parse(m.GetIdpId())
	if err != nil {
		return nil, apperr.ToConnect(errProviderNotFound)
	}
	r, err := h.svc.LoginExternal(ctx, idpID, m.GetLogin(), m.GetPassword(), req.Header().Get("User-Agent"))
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := connect.NewResponse(&werbotv1.LoginExternalResponse{
		MfaRequired: r.MFAToken != "", MfaToken: r.MFAToken, Methods: r.Methods, WebauthnOptions: r.WebAuthnOptions,
	})
	if r.Token != "" {
		res.Header().Add("Set-Cookie", h.sessionCookie(r.Token, sessionMaxAge))
	}
	return res, nil
}
