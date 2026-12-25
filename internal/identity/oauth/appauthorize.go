package oauth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// The login of an application client: /oauth/authorize stores the request, the
// login page approves it with ApproveAppAuthRequest without asking the user,
// and the callback hands the application its code. Every step that would
// redirect to the application checks the redirect_uri again (appClientFor),
// and the callback also needs the proof that only the approving browser got.
//
// Any page can start a login that ends without a click, so it is for the
// application to tie state to the browser that began it.

// appProofLabel starts the text that callbackProof signs.
const appProofLabel = "werbot app login callback\x00"

var errAppAddress = fmt.Errorf("redirect_uri does not match the application address: %w", apperr.ErrFailedPrecondition)

// appClientFor is the application client clientID, when redirectURI is
// registered for it, byte for byte, and on the address its application has
// now: the old one may be another's.
func (s *storage) appClientFor(ctx context.Context, clientID, redirectURI string) (AppClient, error) {
	c, err := s.findAppClient(ctx, clientID)
	if err != nil {
		return AppClient{}, err
	}
	app, err := s.apps.App(ctx, c.OrgID, c.ResourceID)
	if err != nil {
		return AppClient{}, err
	}
	if !slices.Contains(c.RedirectURIs, redirectURI) || !strings.HasPrefix(redirectURI, app.Origin+"/") {
		return AppClient{}, errAppAddress
	}
	return c, nil
}

// logAppRefusal logs why a step of an application's login or its userinfo was
// refused: a refusal or a client that hung up at info, a failure to check at
// error.
func logAppRefusal(ctx context.Context, clientID string, err error) {
	level := slog.LevelError
	if slices.ContainsFunc([]error{apperr.ErrNotFound, apperr.ErrPermissionDenied, apperr.ErrFailedPrecondition, apperr.ErrInvalidArgument, context.Canceled},
		func(info error) bool { return errors.Is(err, info) }) {
		level = slog.LevelInfo
	}
	slog.Log(ctx, level, "oauth: application client refused", "client_id", clientID, "err", err)
}

// validAppAuthorize: one client_id of an application client and one
// redirect_uri that appClientFor accepts; anything else is a 400.
func (s *storage) validAppAuthorize(ctx context.Context, form url.Values) (*AppClient, int) {
	if len(form["client_id"]) != 1 || len(form["redirect_uri"]) != 1 {
		return nil, http.StatusBadRequest
	}
	c, err := s.appClientFor(ctx, form.Get("client_id"), form.Get("redirect_uri"))
	if err != nil {
		logAppRefusal(ctx, form.Get("client_id"), err)
		return nil, http.StatusBadRequest
	}
	return &c, 0
}

// callbackProof is what the callback of the application's request id needs
// besides the id, which whoever began the login knows: an HMAC of the id
// under the CryptoKey, so every replica accepts it. The approval alone gives
// it out.
func (s *storage) callbackProof(id uuid.UUID) string {
	key := s.keys.CryptoKey()
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte(appProofLabel + id.String()))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// checkAppCallback refuses the callback of an application's request without
// its callbackProof, whatever became of the request, and one whose client has
// ended or whose redirect_uri appClientFor no longer accepts, before op
// redirects to it with a code or an error. Other clients pass.
func (s *storage) checkAppCallback(ctx context.Context, a *authRequest) error {
	if a.ClientKind != ClientKindApp {
		return nil
	}
	if !hmac.Equal([]byte(requestInfo(ctx).proof), []byte(s.callbackProof(a.ID))) {
		return errAuthRequestNotFound
	}
	if _, err := s.appClientFor(ctx, a.ClientID, a.RedirectUri); err != nil {
		logAppRefusal(ctx, a.ClientID, err)
		return errAuthRequestNotFound
	}
	return nil
}

// ApproveAppAuthRequest approves the pending request id of an application
// client as the caller, a browser session, and returns the URL that hands the
// application its code, with the callbackProof. A caller who may not open the
// application gets the redirect_uri with access_denied instead, and the
// request ends. A request of another client kind is ErrNotFound: those need
// consent. Audit idp.oidc.login.
func (p *Provider) ApproveAppAuthRequest(ctx context.Context, pr principal.Principal, id uuid.UUID) (string, error) {
	if err := requireCookie(pr); err != nil {
		return "", err
	}
	if pr.SessionID == uuid.Nil {
		return "", fmt.Errorf("a login needs a browser session: %w", apperr.ErrPermissionDenied)
	}
	var r dbq.GetPendingAppRequestRow
	err := dbx.System(ctx, p.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		r, err = dbq.New(tx).GetPendingAppRequest(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoRequest
		}
		return err
	})
	if err != nil {
		return "", err
	}
	c, err := p.st.appClientFor(ctx, r.ClientID, r.RedirectUri)
	if err != nil {
		return "", err
	}
	switch ok, err := p.mayOpen(ctx, pr, c); {
	case err != nil:
		return "", err
	case !ok:
		return p.denyApp(ctx, id, r)
	}
	return p.approveApp(ctx, pr, id, c)
}

// mayOpen reports whether pr is a member of the organization of c and may
// open its application now; only a failed check is an error.
func (p *Provider) mayOpen(ctx context.Context, pr principal.Principal, c AppClient) (bool, error) {
	if pr.OrgID != c.OrgID {
		return false, nil
	}
	_, err := p.users.Membership(ctx, c.OrgID, pr.UserID)
	if err == nil {
		err = p.apps.Access(ctx, c.OrgID, pr.UserID, c.ResourceID, clientip.From(ctx))
	}
	if errors.Is(err, apperr.ErrNotFound) || errors.Is(err, apperr.ErrPermissionDenied) {
		return false, nil
	}
	return err == nil, err
}

// denyApp ends the pending request id and returns its redirect_uri, which
// has no query, with access_denied.
func (p *Provider) denyApp(ctx context.Context, id uuid.UUID, r dbq.GetPendingAppRequestRow) (string, error) {
	if err := p.update(ctx, errNoRequest, func(tx pgx.Tx) (int64, error) { return dbq.New(tx).DenyAppRequest(ctx, id) }); err != nil {
		return "", err
	}
	q := url.Values{"error": {"access_denied"}, "iss": {p.issuer}}
	if r.State != "" {
		q.Set("state", r.State)
	}
	return r.RedirectUri + "?" + q.Encode(), nil
}

// approveApp binds the pending request id to the caller, as ApproveAuthRequest does, so
// the code ends with the session that approved it, and audits the login in one
// transaction.
func (p *Provider) approveApp(ctx context.Context, pr principal.Principal, id uuid.UUID, c AppClient) (string, error) {
	err := dbx.System(ctx, p.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		if err := lockCaller(ctx, tx, pr); err != nil {
			return err
		}
		n, err := dbq.New(tx).ApproveAuthRequest(ctx, dbq.ApproveAuthRequestParams{ID: id, UserID: &pr.UserID, OrgID: &c.OrgID,
			IdpBound: pr.IdPBound, SessionID: &pr.SessionID})
		if err == nil && n == 0 {
			return errNoRequest
		}
		if err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &c.OrgID, ActorUserID: &pr.UserID, ActorKind: "user", Action: "idp.oidc.login",
			TargetType: "resource", TargetID: c.ResourceID.String(), IP: clientip.From(ctx),
			Data: map[string]any{"client_id": c.ClientID, "resource_id": c.ResourceID.String()},
		})
	})
	if err != nil {
		return "", err
	}
	return p.callbackURL(id) + "&proof=" + p.st.callbackProof(id), nil
}
