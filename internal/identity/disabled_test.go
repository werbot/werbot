package identity

import (
	"context"
	"net/url"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// disable disables the membership of userID in orgID with reason scim, as
// a raw UPDATE.
func disable(t *testing.T, pool *pgxpool.Pool, orgID, userID uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		"UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", orgID, userID)
	require.NoError(t, err)
}

// TestDisabledMemberEntryPoints: every entry point lets alice in while she
// is enabled and refuses her once disabled; a wrong password still answers
// invalid credentials, and an external login changes no membership.
func TestDisabledMemberEntryPoints(t *testing.T) {
	s := newCLIStand(t)
	ctx := context.Background()
	org := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, org, "alice", principal.RoleMember)
	actx, cookie := loginCtx(t, s.svc, "alice")
	line, _ := newEd25519(t, "")
	k, err := s.svc.AddSSHKey(actx, "k", line)
	require.NoError(t, err)
	pa := s.asBearer(t, s.cliLogin(t, org, alice).AccessToken, principal.RoleMember)
	cert := sshca.Identity{OrgID: org, UserID: alice, CLISessionID: pa.CLISessionID, Login: "alice"}
	ref, in := linkRef(s.pool, org, seedProvider(t, s.pool, org, "corp", true)), externalIn("sub-a", "alice@example.com")
	lookups := map[string]func() error{
		"Membership":       func() error { _, err := s.svc.Membership(ctx, org, alice); return err },
		"LookupSSHKey":     func() error { _, err := s.svc.LookupSSHKey(ctx, org, k.FingerprintSHA256); return err },
		"LookupLogin":      func() error { _, err := s.svc.LookupLogin(ctx, org, "alice"); return err },
		"LookupUser":       func() error { _, err := s.svc.LookupUser(ctx, org, alice); return err },
		"AuthenticateCert": func() error { _, err := s.svc.AuthenticateCert(ctx, org, cert); return err },
	}
	for name, f := range lookups {
		require.NoError(t, f(), "positive control: "+name)
	}
	_, err = s.svc.AuthenticateSession(ctx, cookie)
	require.NoError(t, err, "positive control: cookie")
	_, err = extLogin(t, s.svc, ref, in)
	require.NoError(t, err, "positive control: external login")
	members := countRows(t, s.pool, "SELECT count(*) FROM membership")

	disable(t, s.pool, org, alice)
	_, err = s.svc.Login(ctx, "alice@example.com", testPassword, "test")
	require.ErrorIs(t, err, ErrMembershipDisabled)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.EqualError(t, err, "membership disabled: permission denied")
	_, err = s.svc.Login(ctx, "alice@example.com", "wrong password", "test")
	require.ErrorIs(t, err, errInvalidCredentials, "no disabled state without the password")
	_, err = s.svc.AuthenticateSession(ctx, cookie)
	require.ErrorIs(t, err, apperr.ErrUnauthenticated)
	for name, f := range lookups {
		require.ErrorIs(t, f(), ErrMembershipDisabled, name)
	}
	_, err = extLogin(t, s.svc, ref, in)
	require.ErrorIs(t, err, ErrMembershipDisabled)
	assert.Equal(t, members, countRows(t, s.pool, "SELECT count(*) FROM membership"))
	assert.Equal(t, 1, countRows(t, s.pool, "SELECT count(*) FROM membership WHERE user_id = $1 AND disabled_at IS NOT NULL", alice))
}

// TestBearerRejectsDisabledMember: a live access token stops working once
// its member is disabled.
func TestBearerRejectsDisabledMember(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	bob := seedUser(t, s.pool, org, "bob", principal.RoleMember)
	tr := s.cliLogin(t, org, bob)
	_, err := s.auth().GetSession(context.Background(), bearer(&werbotv1.GetSessionRequest{}, tr.AccessToken))
	require.NoError(t, err, "positive control")

	disable(t, s.pool, org, bob)
	_, err = s.auth().GetSession(context.Background(), bearer(&werbotv1.GetSessionRequest{}, tr.AccessToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

// TestLoginPicksEnabledMembership: a user disabled in the first
// organization signs in to the next enabled one.
func TestLoginPicksEnabledMembership(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org1, org2 := seedOrg(t, pool, "One"), seedOrg(t, pool, "Two")
	alice := seedUser(t, pool, org1, "alice", principal.RoleMember)
	_, err := pool.Exec(context.Background(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", org2, alice)
	require.NoError(t, err)
	_, cookie := loginCtx(t, svc, "alice")
	p, err := svc.AuthenticateSession(context.Background(), cookie)
	require.NoError(t, err)
	require.Equal(t, org1, p.OrgID, "positive control: the first membership")

	disable(t, pool, org1, alice)
	_, cookie = loginCtx(t, svc, "alice")
	p, err = svc.AuthenticateSession(context.Background(), cookie)
	require.NoError(t, err)
	assert.Equal(t, org2, p.OrgID)
}

// TestListMembersShowsDisabled: the service and the RPC show when and why a
// member was disabled; an enabled member has neither.
func TestListMembersShowsDisabled(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")
	ids, err := svc.DisabledMembers(ctx, org, []uuid.UUID{bob})
	require.NoError(t, err)
	require.Empty(t, ids, "positive control")
	disable(t, pool, org, bob)
	ids, err = svc.DisabledMembers(ctx, org, nil)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{bob}, ids)
	stranger := seedUser(t, pool, seedOrg(t, pool, "Other"), "stranger", principal.RoleMember)
	ids, err = svc.DisabledMembers(ctx, org, []uuid.UUID{stranger, bob, stranger})
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{bob, stranger}, ids, "a member of another organization is none here")

	members, _, err := svc.ListMembers(ctx)
	require.NoError(t, err)
	require.Len(t, members, 2)
	for _, m := range members {
		if m.User.ID == bob {
			require.NotNil(t, m.DisabledAt)
			assert.Equal(t, "scim", m.DisabledReason)
		} else {
			assert.Nil(t, m.DisabledAt)
			assert.Empty(t, m.DisabledReason)
		}
	}

	res, err := NewHandler(svc).ListMembers(ctx, connect.NewRequest(&werbotv1.ListMembersRequest{}))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetMembers(), 2)
	for _, m := range res.Msg.GetMembers() {
		if m.GetUser().GetId() == bob.String() {
			assert.NotNil(t, m.GetDisabledAt())
			assert.Equal(t, "scim", m.GetDisabledReason())
		} else {
			assert.Nil(t, m.GetDisabledAt())
			assert.Empty(t, m.GetDisabledReason())
		}
	}
}

// TestDeviceApproveRejectsDisabledMember: with the real oauth.Users, a
// disabled member's browser approves no device code.
func TestDeviceApproveRejectsDisabledMember(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	bob := seedUser(t, s.pool, org, "bob", principal.RoleMember)
	s.cliLogin(t, org, bob) // positive control: approves and gets tokens
	var dr struct {
		UserCode string `json:"user_code"`
	}
	s.postForm(t, "/oauth/device_authorization", url.Values{"client_id": {oauth.ClientCLI}, "scope": {"openid offline_access"}}, &dr)

	disable(t, s.pool, org, bob)
	browser := principal.Principal{UserID: bob, OrgID: org, AuthMethod: principal.AuthMethodCookie}
	require.ErrorIs(t, s.prov.ApproveDeviceCode(context.Background(), browser, dr.UserCode), ErrMembershipDisabled)
	assert.Equal(t, 1, countRows(t, s.pool, "SELECT count(*) FROM oauth_device_code WHERE status = 'pending'"))
}

// TestCreateSessionRefusesDisabled: the one session opener (password,
// external, MFA completion and invite logins all call it) stores no session
// for a disabled or a missing membership.
func TestCreateSessionRefusesDisabled(t *testing.T) {
	svc, pool, p := newMFATest(t)
	other := seedOrg(t, pool, "Other")
	ctx := context.Background()
	open := func(orgID uuid.UUID) error {
		return dbx.System(ctx, pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
			_, err := svc.createSession(ctx, newStore(tx), p.UserID, orgID, false, "ua")
			return err
		})
	}
	require.NoError(t, open(p.OrgID), "positive control")
	require.Equal(t, 1, sessionsOf(t, pool, p.UserID))

	disable(t, pool, p.OrgID, p.UserID)
	require.ErrorIs(t, open(p.OrgID), ErrMembershipDisabled)
	require.ErrorIs(t, open(other), ErrMembershipDisabled, "no membership")
	assert.Equal(t, 1, sessionsOf(t, pool, p.UserID))
}

// TestExternalLoginDisabledNoSideEffects: a form login of a disabled member
// with a second factor writes no link, no mapping change and no mfa_login
// token.
func TestExternalLoginDisabledNoSideEffects(t *testing.T) {
	svc, pool, p := newMFATest(t)
	dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, p.UserID)
	ref := formRef(t, svc, p)
	ref.Mapping = []ClaimMapping{roleRule(principal.RoleAdmin)}
	in := roleIn(externalIn("sub-a", "alice@example.com"), principal.RoleAdmin)
	var calls []linkCall
	ref = spyLinks(ref, &calls)
	ctx := context.Background()
	links := func() int { return countRows(t, pool, "SELECT count(*) FROM user_idp_link") }
	tokens := func() int { return countRows(t, pool, "SELECT count(*) FROM one_time_token WHERE kind = 'mfa_login'") }
	role := func() (r string) {
		require.NoError(t, pool.QueryRow(ctx, "SELECT role FROM membership WHERE user_id = $1", p.UserID).Scan(&r))
		return r
	}

	disable(t, pool, p.OrgID, p.UserID)
	_, err := svc.ExternalLogin(ctx, ref, in, "ua")
	require.ErrorIs(t, err, ErrMembershipDisabled)
	assert.Empty(t, calls, "Link is never called")
	assert.Zero(t, links())
	assert.Zero(t, tokens())
	assert.Equal(t, principal.RoleMember, role(), "the mapping changed nothing")

	_, err = pool.Exec(ctx, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE user_id = $1", p.UserID)
	require.NoError(t, err)
	res, err := svc.ExternalLogin(ctx, ref, in, "ua")
	require.NoError(t, err, "positive control: enabled again")
	require.NotEmpty(t, res.MFAToken)
	assert.Equal(t, 1, links())
	assert.Equal(t, 1, tokens())
	assert.Equal(t, principal.RoleAdmin, role())
}

// TestCompleteMFARejectsDisabledMember: an mfa_token issued before the
// member was disabled opens no session and writes no auth.login.
func TestCompleteMFARejectsDisabledMember(t *testing.T) {
	svc, pool, p := newMFATest(t)
	secret := dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, p.UserID)
	ctx := context.Background()
	control := loginMFA(t, svc)
	_, err := svc.CompleteMFA(ctx, control.MFAToken, MFAProof{TOTP: codeAt(t, secret, currentStep())}, "test")
	require.NoError(t, err, "positive control")
	require.Equal(t, 1, sessionsOf(t, pool, p.UserID))
	require.Equal(t, 1, loginAudits(t, pool))

	res := loginMFA(t, svc)
	disable(t, pool, p.OrgID, p.UserID)
	_, err = svc.Login(ctx, "alice@example.com", testPassword, "test")
	require.ErrorIs(t, err, ErrMembershipDisabled, "a new login is refused before any mfa_token")
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM one_time_token WHERE kind = 'mfa_login' AND used_at IS NULL"))
	_, err = svc.CompleteMFA(ctx, res.MFAToken, MFAProof{TOTP: codeAt(t, secret, currentStep()+1)}, "test")
	require.ErrorIs(t, err, ErrMembershipDisabled)
	assert.Equal(t, 1, sessionsOf(t, pool, p.UserID))
	assert.Equal(t, 1, loginAudits(t, pool))
	assert.Zero(t, countRows(t, pool, "SELECT count(*) FROM audit_event WHERE action = 'auth.mfa.fail'"), "a right factor is no failure")
}
