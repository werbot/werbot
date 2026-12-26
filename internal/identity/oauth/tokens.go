package oauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// claimOrg is the private claim of the access token that names its organization.
const claimOrg = "werbot_org"

// newRefreshToken returns a refresh token (wrt_ + 32 random bytes) and its hash.
func newRefreshToken() (raw string, hash []byte) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	raw = "wrt_" + base64.RawURLEncoding.EncodeToString(b)
	return raw, hashSecret(raw)
}

// CreateAccessToken implements op.Storage: only a token exchange issues an
// access token alone (exchangeToken). Every other grant of werbot-cli comes
// with a refresh token, so a token without one is a request without offline_access.
func (*storage) CreateAccessToken(ctx context.Context, request op.TokenRequest) (string, time.Time, error) {
	if id, exp, ok := exchangeToken(ctx, request); ok {
		return id, exp, nil
	}
	return "", time.Time{}, oidc.ErrInvalidScope().WithDescription("offline_access required")
}

// CreateAccessAndRefreshTokens implements op.Storage. The access token id
// (jti) is the cli_session id. The resource of a code exchange is the stored
// one; a refresh may omit it (RFC 8707 §2.2) but never names another. A
// refused resource leaves the code and the refresh token unused.
func (s *storage) CreateAccessAndRefreshTokens(ctx context.Context, request op.TokenRequest, current string) (string, string, time.Time, error) {
	sent := requestInfo(ctx).resources
	switch req := request.(type) {
	case *authRequest:
		if !resourceOK(sent, req.resource(), false) {
			return "", "", time.Time{}, errInvalidTarget()
		}
		// Of concurrent exchanges of one code exactly one deletes the row.
		id, refresh, expires, err := s.openSession(ctx, "loopback", req.orgID(), req.UserID, func(ctx context.Context, q *dbq.Queries) (dbq.ConsumeAuthRequestRow, error) {
			return q.ConsumeAuthRequest(ctx, dbq.ConsumeAuthRequestParams{ID: req.ID, CodeHash: req.codeHash})
		})
		if errors.Is(err, orgstate.ErrSignInBusy) {
			err = errBusy().WithParent(err)
		}
		return id, refresh, expires, err
	case *op.DeviceAuthorizationState:
		return s.exchangeDevice(ctx)
	case *refreshRequest:
		if !resourceOK(sent, s.refreshResource(req.ClientID), true) {
			return "", "", time.Time{}, errInvalidTarget()
		}
		return s.rotate(ctx, req, current)
	default:
		return "", "", time.Time{}, errNoFlow
	}
}

// openSession consumes a grant that userID approved in orgID and opens its
// cli_session, audited as cli.login of flow, in one transaction; a grant
// already consumed (or ended with the session that approved it) is
// invalid_grant, and so is one of a disabled member or of an organization that is
// not active, which stays unspent, as it does with orgstate.ErrSignInBusy.
func (s *storage) openSession(ctx context.Context, flow string, orgID uuid.UUID, userID *uuid.UUID, consume func(context.Context, *dbq.Queries) (dbq.ConsumeAuthRequestRow, error)) (string, string, time.Time, error) {
	if userID == nil {
		return "", "", time.Time{}, oidc.ErrInvalidGrant().WithDescription("invalid code")
	}
	raw, hash := newRefreshToken()
	var id uuid.UUID
	err := signIn(ctx, s.pool, *userID, func(ctx context.Context, tx pgx.Tx) error {
		q := dbq.New(tx)
		var row dbq.ConsumeAuthRequestRow
		_, err := q.LockMember(ctx, dbq.LockMemberParams{OrgID: orgID, UserID: userID})
		if err == nil {
			err = orgstate.RequireActive(ctx, tx, orgID)
		}
		if inactiveOrg(err) {
			return errInactiveOrg()
		}
		if err == nil {
			row, err = consume(ctx, q)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return oidc.ErrInvalidGrant().WithDescription("invalid code")
		}
		if err != nil {
			return err
		}
		id, err = q.CreateCLISession(ctx, dbq.CreateCLISessionParams{
			OrgID: *row.OrgID, UserID: *row.UserID, ClientID: row.ClientID, Hostname: row.ClientHostname,
			Ip: row.ClientIp, RefreshHash: hash, AgentID: row.AgentID, IdpBound: row.IdpBound,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("organization %s has no settings", *row.OrgID)
		}
		if err != nil {
			return err
		}
		var ip netip.Addr
		if row.ClientIp != nil {
			ip = *row.ClientIp
		}
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: row.OrgID, ActorUserID: row.UserID, ActorKind: "user", Action: "cli.login",
			TargetType: "cli_session", TargetID: id.String(), IP: ip,
			Data: map[string]any{"client_id": row.ClientID, "hostname": row.ClientHostname, "flow": flow},
		})
	})
	if err != nil {
		return "", "", time.Time{}, err
	}
	return id.String(), raw, time.Now().Add(AccessTokenTTL), nil
}

// errBusy tells a client that its code is good for another try. OAuth names the error for the
// authorization endpoint only; server_error would say that nothing helps.
func errBusy() *oidc.Error {
	return &oidc.Error{ErrorType: "temporarily_unavailable", Description: "the server is busy, send the same request again"}
}

// inactiveOrg reports whether err is the refusal of an organization that is not active.
func inactiveOrg(err error) bool {
	return errors.Is(err, orgstate.ErrSuspended) || errors.Is(err, orgstate.ErrPendingDeletion) || errors.Is(err, orgstate.ErrPurging)
}

// errInactiveOrg tells a client that an organization that is not active gives no token.
func errInactiveOrg() error {
	return oidc.ErrInvalidGrant().WithDescription("organization is not active")
}

// GetPrivateClaimsFromRequest implements op.CanGetPrivateClaimsFromRequest:
// the access token names its organization and, for a URL client, its agent
// (tokenClaims). ID tokens never get them.
func (*storage) GetPrivateClaimsFromRequest(ctx context.Context, request op.TokenRequest, _ []string) (map[string]any, error) {
	switch req := request.(type) {
	case *authRequest:
		return tokenClaims(req.orgID(), req.mcpAgent(), req.GetScopes()), nil
	case *op.DeviceAuthorizationState:
		d := requestInfo(ctx).device
		if d == nil {
			return nil, errNoFlow
		}
		return tokenClaims(d.orgID, nil, nil), nil
	case *refreshRequest:
		return tokenClaims(req.OrgID, req.mcpAgent(), req.GetScopes()), nil
	default:
		return nil, errNoFlow
	}
}
