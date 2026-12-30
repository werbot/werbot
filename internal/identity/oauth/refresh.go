package oauth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// Refresh tokens are stored only as SHA-256. Each refresh rotates the token
// and keeps the previous hash: that token coming back is a replay and ends
// the cli_session.

var (
	errRefreshUnknown = errors.New("refresh token unknown or ended") // op answers invalid_grant
	errRefreshReuse   = errors.New("refresh token reused: cli_session revoked")
	errNotRotated     = fmt.Errorf("refresh token not rotated: %w", apperr.ErrUnavailable)
)

// rotateTry is how long one try of a rotation may take, its COMMIT included.
const rotateTry = 4 * time.Second

// refreshRequest is a live cli_session found by its refresh token;
// mcpResource is the audience of a URL client's tokens.
type refreshRequest struct {
	dbq.GetLiveCLISessionRow
	scopes      []string
	mcpResource string
}

var _ op.RefreshTokenRequest = (*refreshRequest)(nil)

func (*refreshRequest) GetAMR() []string               { return nil }
func (*refreshRequest) GetAuthTime() time.Time         { return time.Time{} }
func (r *refreshRequest) GetClientID() string          { return r.ClientID }
func (r *refreshRequest) GetScopes() []string          { return r.scopes }
func (r *refreshRequest) GetSubject() string           { return r.UserID.String() }
func (r *refreshRequest) SetCurrentScopes(sc []string) { r.scopes = sc }

// GetAudience: a URL client's access token is for the MCP resource; an
// agent profile's (werbot-cli with an agent) for the exchange only; any
// other for the API. Keyed on the client: an MCP session has an agent too.
func (r *refreshRequest) GetAudience() []string {
	switch {
	case r.ClientID != ClientCLI:
		return []string{r.mcpResource}
	case r.AgentID != nil:
		return []string{AudienceAgentExchange}
	}
	return []string{Audience}
}

// mcpAgent is the agent of a URL client's session; nil for werbot-cli.
func (r *refreshRequest) mcpAgent() *uuid.UUID {
	if r.ClientID == ClientCLI {
		return nil
	}
	return r.AgentID
}

// refreshScopes are the scopes of a refreshed token: those of an MCP client
// for a URL client, of the CLI otherwise.
func refreshScopes(clientID string) []string {
	if clientID == ClientCLI {
		return []string{oidc.ScopeOpenID, oidc.ScopeOfflineAccess}
	}
	return []string{ScopeMCP, oidc.ScopeOfflineAccess}
}

// TokenRequestByRefreshToken implements op.Storage: the session of a live
// token (not revoked, before expires_at, absolute_expires_at and created_at
// + cli_session_max of the current settings). The previous token of a session
// revokes it (refresh_reuse, audited as cli_session.revoke by the system).
// Before the rotation the user's IdPs are asked (idpRecheck). Every refusal is
// invalid_grant; a token that could not be looked up is none (notRead).
func (s *storage) TokenRequestByRefreshToken(ctx context.Context, token string) (op.RefreshTokenRequest, error) {
	hash := hashSecret(token)
	var (
		req    *refreshRequest
		reused bool
	)
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		row, err := q.GetLiveCLISession(ctx, hash)
		if err == nil {
			req = &refreshRequest{GetLiveCLISessionRow: row, scopes: refreshScopes(row.ClientID), mcpResource: s.mcpResource}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		r, err := q.RevokeReusedCLISession(ctx, hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return errRefreshUnknown
		}
		if err != nil {
			return err
		}
		reused = true // commit the revoke, then refuse
		if err := auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &r.OrgID, ActorKind: "system", Action: "cli_session.revoke",
			TargetType: "cli_session", TargetID: r.ID.String(), IP: requestInfo(ctx).ip,
			Data: map[string]any{"reason": "refresh_reuse"},
		}); err != nil {
			return err
		}
		return s.endSessionRuns(ctx, tx, r.ID, "refresh_reuse")
	})
	switch {
	case errors.Is(err, errRefreshUnknown):
		return nil, err
	case err != nil:
		return nil, notRead(ctx, err)
	case reused:
		return nil, errRefreshReuse
	}
	return req, s.idpRecheck(ctx, req)
}

// idpRecheck runs Config.IdPCheck for req's user; its error (the IdP refused
// the user, whose sessions are revoked by then) refuses the renewal.
func (s *storage) idpRecheck(ctx context.Context, req *refreshRequest) error {
	if s.idpCheck == nil {
		return nil
	}
	if err := s.idpCheck(ctx, req.OrgID, req.UserID); err != nil {
		return fmt.Errorf("refresh refused by the identity provider: %w", err)
	}
	return nil
}

// rotate replaces the refresh token of req's session in one statement and
// slides expires_at to least(now + cli_session_ttl, absolute_expires_at,
// created_at + cli_session_max). Of concurrent rotations of one token only
// one matches; the others get invalid_grant and the session stays live.
// While the database is busy or away it tries again with the same new token, so a rotation
// whose COMMIT was not answered is found by the next try, which gives out its token. When no try
// gets an answer, the client does not get the new token, though it may be in force.
func (s *storage) rotate(ctx context.Context, req *refreshRequest, current string) (string, string, time.Time, error) {
	raw, hash := newRefreshToken()
	err := dbx.Again(ctx, errNotRotated, dbx.Repeatable(func(ctx context.Context, fn func(pgx.Tx) error) error {
		ctx, cancel := context.WithTimeout(ctx, rotateTry) // of the COMMIT too: the next try sees what became of it
		defer cancel()
		return dbx.System(ctx, s.pool, dbx.ReasonLogin, fn)
	}), func(ctx context.Context, tx pgx.Tx) error {
		ctx, cancel := context.WithTimeout(ctx, rotateTry)
		defer cancel()
		q := dbq.New(tx)
		n, err := q.RotateCLISession(ctx, dbq.RotateCLISessionParams{NewHash: hash, ID: req.ID, RefreshHash: hashSecret(current)})
		if err == nil && n == 0 { // another request was first, or an earlier try of this one
			_, err = q.GetLiveCLISession(ctx, hash)
		}
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", time.Time{}, oidc.ErrInvalidGrant().WithDescription("refresh token already used")
	}
	if err != nil {
		return "", "", time.Time{}, notDone(ctx, err)
	}
	return req.ID.String(), raw, time.Now().Add(AccessTokenTTL), nil
}

// GetRefreshTokenInfo implements op.AuthStorage for /oauth/revoke: the user
// and cli_session of a refresh token. An unknown token is
// op.ErrInvalidRefreshToken, so op tries it as an access token (jti).
func (s *storage) GetRefreshTokenInfo(ctx context.Context, clientID, token string) (userID, tokenID string, err error) {
	var row dbq.GetCLISessionByRefreshRow
	err = dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		var err error
		row, err = dbq.New(tx).GetCLISessionByRefresh(ctx, dbq.GetCLISessionByRefreshParams{RefreshHash: hashSecret(token), ClientID: clientID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", op.ErrInvalidRefreshToken
	}
	if err != nil {
		return "", "", err
	}
	return row.UserID.String(), row.ID.String(), nil
}

// RevokeToken implements op.AuthStorage: tokenOrID is a cli_session id and
// userID its user when op matched the token (refresh token or access token
// jti); the session ends as logout, audited as cli.logout. Anything else,
// the raw token included, is not an error (RFC 7009 §2.2). While others hold the session it
// tries again (dbx.Again), as the client forgets its token after one request; when all tries
// are used up the session is live and the answer is that of busyAnswer.
func (s *storage) RevokeToken(ctx context.Context, tokenOrID, userID, _ string) *oidc.Error {
	id, err1 := parseID(tokenOrID)
	user, err2 := parseID(userID)
	if err1 != nil || err2 != nil {
		return nil
	}
	err := dbx.Again(ctx, errNotRevoked, func(ctx context.Context, fn func(pgx.Tx) error) error {
		return dbx.System(ctx, s.pool, dbx.ReasonLogin, fn)
	}, func(ctx context.Context, tx pgx.Tx) error {
		org, err := dbq.New(tx).LogoutCLISession(ctx, dbq.LogoutCLISessionParams{ID: id, UserID: user})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already ended
		}
		if err != nil {
			return err
		}
		if err := auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &org, ActorUserID: &user, ActorKind: "user", Action: "cli.logout",
			TargetType: "cli_session", TargetID: id.String(), IP: requestInfo(ctx).ip,
		}); err != nil {
			return err
		}
		return s.endSessionRuns(ctx, tx, id, "logout")
	})
	if errors.Is(err, errNotRevoked) {
		requestInfo(ctx).busy = true
		return errBusy().WithParent(err)
	}
	if err != nil {
		return oidc.ErrServerError().WithParent(err)
	}
	return nil
}
