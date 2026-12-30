package identity

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

var reservedLogins = []string{"admin", "administrator", "root"}

func loginOf(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) string {
	t.Helper()
	return userRow(t, pool, id)[1]
}

func TestSetupRefusesReservedLogin(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx := context.Background()
	for _, login := range reservedLogins {
		_, err := svc.Setup(ctx, setupInput("owner@example.com", login), "test")
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, login)
		assert.ErrorContains(t, err, `login "`+login+`" is reserved, choose another`)
	}
	assert.Zero(t, countRows(t, pool, "SELECT count(*) FROM users"))

	_, err := svc.Setup(ctx, setupInput("owner@example.com", "admin1"), "test")
	require.NoError(t, err, "only the exact names are reserved")
}

func TestAcceptInviteRefusesReservedLogin(t *testing.T) {
	svc, pool, q := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	ctx, _ := loginCtx(t, svc, "alice")
	raw := invite(ctx, t, svc, q, "bob@example.com", principal.RoleMember)

	bg := context.Background()
	in := AcceptInput{Token: raw, Name: "Bob", Password: testPassword}
	for _, login := range reservedLogins {
		in.Login = login
		_, err := svc.AcceptInvite(bg, in, "test")
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, login)
		assert.ErrorContains(t, err, "is reserved")
	}
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM users"))

	in.Login = "rooty"
	_, err := svc.AcceptInvite(bg, in, "test")
	require.NoError(t, err, "the refusals left the token unspent")
}

// TestSignupSkipsReservedLogin: an SSO or SCIM user never fails for the name,
// a reserved one counts as taken.
func TestSignupSkipsReservedLogin(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	ref := signupRef(pool, org, seedProvider(t, pool, org, "corp", true))

	for email, want := range map[string]string{
		"carol@example.com":         "carol",
		"Admin@example.com":         "admin-2",
		"administrator@example.com": "administrator-2",
		"root@example.com":          "root-2",
	} {
		token, err := extLogin(t, svc, ref, externalIn("sub-"+want, email))
		require.NoError(t, err, email)
		p, err := svc.AuthenticateSession(context.Background(), token)
		require.NoError(t, err)
		assert.Equal(t, want, loginOf(t, pool, p.UserID), email)
	}

	id, _, err := provision(t, svc, pool, org, ProvisionInput{Email: "r@x.io", LoginHint: "root"})
	require.NoError(t, err)
	assert.Equal(t, "root-3", loginOf(t, pool, id))
}

// TestReservedLoginKept: a user who already has a reserved login keeps it and
// signs in as before.
func TestReservedLoginKept(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	admin := seedUser(t, pool, org, "admin", principal.RoleOwner)
	ref := linkRef(pool, org, seedProvider(t, pool, org, "corp", true))

	_, password := loginCtx(t, svc, "admin")
	sso, err := extLogin(t, svc, ref, externalIn("sub-admin", "admin@example.com"))
	require.NoError(t, err)
	for _, token := range []string{password, sso} {
		p, err := svc.AuthenticateSession(context.Background(), token)
		require.NoError(t, err)
		assert.Equal(t, admin, p.UserID)
	}
	id, created, err := provision(t, svc, pool, org, ProvisionInput{Email: "admin@example.com"})
	require.NoError(t, err)
	assert.Equal(t, []any{admin, false}, []any{id, created})
	assert.Equal(t, "admin", loginOf(t, pool, admin))
}
