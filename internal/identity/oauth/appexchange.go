package oauth

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// The token side of an application's login: the application proves its secret,
// exchanges its code once for an access token and an ID token of AppTokenTTL,
// never a refresh token or a cli_session, and reads userinfo with the access
// token. Every step reads the stored client again, so a rotated secret and a
// deleted client end at once.

// appTokenPrefix starts the id (jti) of an application's access token,
// app:<oidc_app_client.id>:<32 hex>. No verifier of this server takes it: a
// CLI or MCP token's id is a UUID.
const appTokenPrefix = "app:"

// appClientRow is the stored client that get finds, with its sealed secret;
// ErrNotFound without one, errAppsOff while applications are not served.
func (s *storage) appClientRow(ctx context.Context, get func(*dbq.Queries) (dbq.OidcAppClient, error)) (row dbq.OidcAppClient, err error) {
	if s.apps == nil {
		return row, errAppsOff
	}
	err = dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		row, err = get(dbq.New(tx))
		return orNoAppClient(err)
	})
	return row, err
}

// authorizeAppClient accepts the secret that the application client clientID
// has now; anything else is invalid_client, a database that is away notRead.
func (s *storage) authorizeAppClient(ctx context.Context, clientID, secret string) error {
	row, err := s.appClientRow(ctx, func(q *dbq.Queries) (dbq.OidcAppClient, error) { return q.GetAppClientByClientID(ctx, clientID) })
	if err == nil {
		var want []byte
		want, err = s.appKeys.Open(ctx, row.OrgID, row.SecretCiphertext, row.KeyID)
		if err == nil && subtle.ConstantTimeCompare(want, []byte(secret)) == 1 {
			return nil
		}
	}
	if databaseAway(err) {
		return notRead(ctx, err)
	}
	return oidc.ErrInvalidClient().WithDescription("invalid client_id or client_secret").WithParent(err)
}

// exchangeAppCode uses up the code of an application's request a and returns
// the id and the expiry of its access token. Of concurrent exchanges one
// deletes the row. A user who is no longer an enabled member is
// invalid_grant, and so is a client deleted meanwhile; a resource is
// refused, as on /oauth/authorize, and leaves the code unused.
func (s *storage) exchangeAppCode(ctx context.Context, a *authRequest) (string, time.Time, error) {
	if !resourceOK(requestInfo(ctx).resources, "", false) {
		return "", time.Time{}, errInvalidTarget()
	}
	var c dbq.OidcAppClient
	var userID uuid.UUID
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		row, err := q.ConsumeAuthRequest(ctx, dbq.ConsumeAuthRequestParams{ID: a.ID, CodeHash: a.codeHash})
		if errors.Is(err, pgx.ErrNoRows) {
			return oidc.ErrInvalidGrant().WithDescription("invalid code")
		}
		if err != nil {
			return err
		}
		userID = *row.UserID
		c, err = q.GetAppClientByClientID(ctx, row.ClientID)
		return orNoAppClient(err)
	})
	if err == nil {
		_, err = s.users.Membership(ctx, c.OrgID, userID)
	}
	if err != nil {
		return "", time.Time{}, appGrantError(ctx, err)
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return fmt.Sprintf("%s%s:%x", appTokenPrefix, c.ID, b), time.Now().Add(AppTokenTTL), nil
}

// appGrantError is err as the token endpoint answers it: notRead while the
// database is away, invalid_grant for a user or client that is gone, else a
// server_error whose cause is only logged.
func appGrantError(ctx context.Context, err error) error {
	if databaseAway(err) {
		return notRead(ctx, err)
	}
	switch _, answer := errors.AsType[*oidc.Error](err); {
	case answer:
		return err
	case errors.Is(err, apperr.ErrNotFound), errors.Is(err, apperr.ErrPermissionDenied):
		return oidc.ErrInvalidGrant().WithDescription("the user or the client has ended").WithParent(err)
	}
	return oidc.ErrServerError().WithParent(err)
}

// appIDTokenInfo fills the ID token of the application client clientID with
// what the application learns about userID, whatever the scope.
func (s *storage) appIDTokenInfo(ctx context.Context, info *oidc.UserInfo, userID, clientID string) error {
	c, err := s.appClientRow(ctx, func(q *dbq.Queries) (dbq.OidcAppClient, error) { return q.GetAppClientByClientID(ctx, clientID) })
	var user uuid.UUID
	if err == nil {
		user, err = parseID(userID)
	}
	if err == nil {
		err = s.setAppClaims(ctx, info, c, user)
	}
	if err != nil {
		return appGrantError(ctx, err)
	}
	return nil
}

// appUserinfo answers userinfo for the access token tokenID of an
// application with the claims of its ID token, while the client exists and
// userID is an enabled member; else invalid_token.
func (s *storage) appUserinfo(ctx context.Context, info *oidc.UserInfo, tokenID, userID string) error {
	rowID, _, _ := strings.Cut(strings.TrimPrefix(tokenID, appTokenPrefix), ":")
	id, err1 := parseID(rowID)
	user, err2 := parseID(userID)
	err := errors.Join(err1, err2)
	var c dbq.OidcAppClient
	if err == nil {
		c, err = s.appClientRow(ctx, func(q *dbq.Queries) (dbq.OidcAppClient, error) { return q.GetAppClientByID(ctx, id) })
	}
	if err == nil {
		_, err = s.users.Membership(ctx, c.OrgID, user)
	}
	if err == nil {
		err = s.setAppClaims(ctx, info, c, user)
	}
	if err != nil {
		logAppRefusal(ctx, cmp.Or(c.ClientID, rowID), err)
		return &oidc.Error{ErrorType: "invalid_token"}
	}
	return nil
}

// setAppClaims sets the claims of user for the application of c: those of
// Apps.Claims, and sub and the client's organization over them.
func (s *storage) setAppClaims(ctx context.Context, info *oidc.UserInfo, c dbq.OidcAppClient, user uuid.UUID) error {
	claims, err := s.apps.Claims(ctx, c.OrgID, user, c.ResourceID)
	if err != nil {
		return err
	}
	for name, v := range claims {
		info.AppendClaims(name, v)
	}
	info.AppendClaims("org_id", c.OrgID.String())
	info.Subject = user.String()
	return nil
}

// userinfoUnauthorized gives every refusal of userinfo the form of RFC 6750
// §3.1: op's 403 of a refused SetUserinfoFromToken and its 401 of an expired
// or foreign token become 401 with the challenge invalid_token.
func userinfoUnauthorized(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(unauthorizedWriter{w}, r) })
}

type unauthorizedWriter struct{ http.ResponseWriter }

func (w unauthorizedWriter) WriteHeader(status int) {
	if status == http.StatusForbidden || status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		status = http.StatusUnauthorized
	}
	w.ResponseWriter.WriteHeader(status)
}
