package identity

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// AuthenticateAccessToken resolves a raw access token as a Bearer header
// does: the member's principal, an agent run token with its agent and run;
// a bad token, a header value or a revoked CLI session is ErrUnauthenticated.
func TestAuthenticateAccessToken(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, org, "alice", principal.RoleMember)
	tr := s.cliLogin(t, org, alice)
	ctx := context.Background()

	p, err := s.svc.AuthenticateAccessToken(ctx, s.prov, tr.AccessToken)
	require.NoError(t, err)
	user := s.asBearer(t, tr.AccessToken, principal.RoleMember)
	assert.Equal(t, user, p)

	agent, run := uuid.New(), uuid.New()
	p, err = s.svc.AuthenticateAccessToken(ctx, s.prov, agentToken(t, s, user, agent, run))
	require.NoError(t, err)
	assert.Equal(t, agent, *p.AgentID)
	assert.Equal(t, run, *p.RunID)

	for name, raw := range map[string]string{"garbage": "garbage", "empty": "", "a header": "Bearer " + tr.AccessToken} {
		_, err := s.svc.AuthenticateAccessToken(ctx, s.prov, raw)
		require.ErrorIs(t, err, apperr.ErrUnauthenticated, name)
	}

	_, err = s.cliSessions().RevokeCLISession(ctx, bearer(&werbotv1.RevokeCLISessionRequest{Id: user.CLISessionID.String()}, tr.AccessToken))
	require.NoError(t, err)
	_, err = s.svc.AuthenticateAccessToken(ctx, s.prov, tr.AccessToken)
	require.ErrorIs(t, err, apperr.ErrUnauthenticated, "a revoked CLI session")
}

// An access token of a user who must enroll a second factor (the
// organization's require_mfa covers the user's role, the user has none) is
// refused as the API refuses it; with a factor, or a role the mode does not
// cover, it resolves.
func TestAuthenticateAccessTokenMFAEnrollment(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, org, "alice", principal.RoleMember)
	bob := seedUser(t, s.pool, org, "bob", principal.RoleOwner)
	aliceToken, bobToken := s.cliLogin(t, org, alice).AccessToken, s.cliLogin(t, org, bob).AccessToken
	ctx := context.Background()

	setRequireMFA(t, s.svc, "admins")
	_, err := s.svc.AuthenticateAccessToken(ctx, s.prov, aliceToken)
	require.NoError(t, err, "admins: a member without a factor")
	_, err = s.svc.AuthenticateAccessToken(ctx, s.prov, bobToken)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "admins: an owner without a factor")

	setRequireMFA(t, s.svc, "all")
	_, err = s.svc.AuthenticateAccessToken(ctx, s.prov, aliceToken)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "all: a member without a factor")
	dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, alice)
	_, err = s.svc.AuthenticateAccessToken(ctx, s.prov, aliceToken)
	require.NoError(t, err, "all: a member with a factor")
}
