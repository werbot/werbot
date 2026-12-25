package oidclogin

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/nextpath"
)

// finish signs in the user the IdP vouched for: the ID token claims, with
// the userinfo claims over them, are mapped and handed to ExternalLogin.
func (h *handler) finish(idp IdP) rp.CodeExchangeCallback[*oidc.IDTokenClaims] {
	return func(w http.ResponseWriter, r *http.Request, tokens *oidc.Tokens[*oidc.IDTokenClaims], _ string, party rp.RelyingParty) {
		claims := tokens.IDTokenClaims
		if party.UserinfoEndpoint() != "" {
			info, err := rp.Userinfo[*oidc.UserInfo](r.Context(), tokens.AccessToken, tokens.TokenType, claims.GetSubject(), party)
			if err != nil {
				h.fail(w, r, idp, "userinfo", err)
				return
			}
			claims.SetUserInfo(info)
		}
		ref, id := h.external(idp, claims, tokens.RefreshToken)
		res, err := h.svc.ExternalLogin(r.Context(), ref, id, r.UserAgent())
		if errors.Is(err, identity.ErrNoAccount) {
			http.Redirect(w, r, loginFailed, http.StatusFound)
			return
		}
		if err != nil {
			h.fail(w, r, idp, failStep(err), err)
			return
		}
		next, _ := h.cookies.CheckCookie(r, nextCookie)
		h.cookies.DeleteCookie(w, nextCookie)
		h.cookies.DeleteCookie(w, nonceCookie)
		h.svc.SetSessionCookie(w, res.Token)
		http.Redirect(w, r, nextpath.Safe(next), http.StatusFound) //nolint:gosec // nextpath.Safe keeps a path of this origin only
	}
}

// external is the login of claims at idp: links live in user_idp_link and
// keep the refresh token, sealed.
func (h *handler) external(idp IdP, claims *oidc.IDTokenClaims, refresh string) (identity.IdPRef, identity.ExternalIdentity) {
	all := normalizeClaims(claims.Claims)
	id := identity.ExternalIdentity{Subject: claims.GetSubject(), Email: claims.Email, Name: claims.Name,
		EmailVerified: bool(claims.EmailVerified), Groups: all["groups"], Claims: all}
	ref := identity.IdPRef{OrgID: idp.OrgID, IdPID: idp.ID, Kind: "oidc", AllowSignup: idp.AllowSignup, Mapping: idp.Mapping,
		Lookup: func(ctx context.Context, subject string) (uuid.UUID, bool, error) {
			return h.store.Lookup(ctx, idp.OrgID, idp.ID, subject)
		},
		Link: func(ctx context.Context, tx pgx.Tx, userID uuid.UUID, subject string) error {
			return h.store.Link(ctx, tx, Link{IdPID: idp.ID, OrgID: idp.OrgID, UserID: userID, Subject: subject, Refresh: refresh})
		}}
	return ref, id
}

// failStep names the step of a failed ExternalLogin for the log.
func failStep(err error) string {
	if errors.Is(err, errSeal) {
		return "seal"
	}
	return "login"
}
