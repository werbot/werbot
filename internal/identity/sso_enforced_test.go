package identity

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// orgConnectorFake lists the identity providers of each organization; one
// without a license lists none, as internal/modules wraps it.
type orgConnectorFake struct {
	*formConnectorFake
	byOrg map[uuid.UUID][]sdk.IdPInfo
}

func (f orgConnectorFake) List(_ context.Context, org uuid.UUID) ([]sdk.IdPInfo, error) {
	return f.byOrg[org], nil
}

// setSSO writes sso_enforced as the caller of ctx.
func setSSO(ctx context.Context, svc *Service, on bool) error {
	p, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	_, err = svc.UpdateSettings(ctx, p, OrgSettings{SSOEnforced: on}, []string{"sso_enforced"})
	return err
}

// ssoEnforced reads the stored setting.
func ssoEnforced(t *testing.T, pool *pgxpool.Pool, org uuid.UUID) (on bool) {
	t.Helper()
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT sso_enforced FROM org_setting WHERE org_id = $1", org).Scan(&on))
	return on
}

// assertNeedsProvider checks that err refuses to turn the setting on without an IdP.
func assertNeedsProvider(t *testing.T, err error, msg string) {
	t.Helper()
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, msg)
	assert.ErrorContains(t, err, "sso_enforced requires an enabled identity provider", msg)
}

// TestSSOEnforcedRequiresIdP: the setting turns on only with an enabled
// identity provider of the organization itself, OIDC or of a connector.
func TestSSOEnforcedRequiresIdP(t *testing.T) {
	svc, pool, _ := newTestService(t)
	conn := orgConnectorFake{&formConnectorFake{kind: "saml"}, map[uuid.UUID][]sdk.IdPInfo{}}
	require.NoError(t, svc.cfg.Connectors.Add(conn))
	org, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	ctx, _ := loginCtx(t, svc, "alice")
	h := NewHandler(svc)
	stored := func() bool {
		res, err := h.GetSettings(ctx, connect.NewRequest(&werbotv1.GetSettingsRequest{}))
		require.NoError(t, err)
		return res.Msg.GetSettings().GetSsoEnforced()
	}

	assertNeedsProvider(t, setSSO(ctx, svc, true), "no identity provider")
	idp := seedProvider(t, pool, org, "Off", false)
	seedProvider(t, pool, other, "Foreign", true)
	conn.byOrg[other] = []sdk.IdPInfo{{ID: uuid.New(), Name: "Foreign"}}
	assertNeedsProvider(t, setSSO(ctx, svc, true), "a disabled one and those of another organization")
	assert.False(t, stored())
	require.NoError(t, setSSO(ctx, svc, false), "turning it off needs none")

	conn.byOrg[org] = []sdk.IdPInfo{{ID: uuid.New(), Name: "Corp"}}
	require.NoError(t, setSSO(ctx, svc, true), "a connector")
	assert.True(t, stored())
	require.NoError(t, setSSO(ctx, svc, false))
	assert.False(t, stored())

	delete(conn.byOrg, org)
	_, err := pool.Exec(ctx, "UPDATE idp_oidc SET enabled = true WHERE id = $1", idp)
	require.NoError(t, err)
	res, err := h.UpdateSettings(ctx, connect.NewRequest(&werbotv1.UpdateSettingsRequest{
		Settings: &werbotv1.OrgSettings{SsoEnforced: true}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"sso_enforced"}}}))
	require.NoError(t, err, "OIDC")
	assert.True(t, res.Msg.GetSettings().GetSsoEnforced())
	assert.True(t, stored())
	assert.False(t, ssoEnforced(t, pool, other), "the other organization keeps its setting")
	assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM audit_event WHERE id = (SELECT id FROM audit_event ORDER BY created_at DESC LIMIT 1)
		AND action = 'settings.update' AND org_id = $1 AND data = '{"fields": ["sso_enforced"]}'`, org))
}

// TestOrgIdPs: the enabled providers of one organization by name; a connector
// that fails is skipped.
func TestOrgIdPs(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	saml, ldap := uuid.New(), uuid.New()
	require.NoError(t, svc.cfg.Connectors.Add(orgConnectorFake{&formConnectorFake{kind: "saml"}, map[uuid.UUID][]sdk.IdPInfo{
		org: {{ID: saml, Name: "Corp", Kind: "other"}}, other: {{ID: uuid.New(), Name: "Foreign"}}}}))
	require.NoError(t, svc.cfg.Connectors.Add(orgConnectorFake{&formConnectorFake{kind: "ldap"}, map[uuid.UUID][]sdk.IdPInfo{
		org: {{ID: ldap, Name: "Directory", Password: true}}}}))
	require.NoError(t, svc.cfg.Connectors.Add(&formConnectorFake{kind: "broken", listErr: errors.New("down")}))
	zeta, azure := seedProvider(t, pool, org, "Zeta", true), seedProvider(t, pool, org, "Azure", true)
	seedProvider(t, pool, org, "Old", false)
	foreign := seedProvider(t, pool, other, "Foreign", true)

	got, err := svc.orgIdPs(t.Context(), org)
	require.NoError(t, err)
	assert.Equal(t, []LoginMethod{
		{Kind: "sso", IdPID: azure, Name: "Azure", IdPKind: "oidc"},
		{Kind: "sso", IdPID: saml, Name: "Corp", IdPKind: "saml"},
		{Kind: "sso", IdPID: ldap, Name: "Directory", IdPKind: "ldap", Password: true},
		{Kind: "sso", IdPID: zeta, Name: "Zeta", IdPKind: "oidc"},
	}, got)
	got, err = svc.orgIdPs(t.Context(), other)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Contains(t, got, LoginMethod{Kind: "sso", IdPID: foreign, Name: "Foreign", IdPKind: "oidc"})
}

// TestSSOEnforcedEndsSessions: turning the setting on ends the cookie sessions
// of admins and members in the organization, but not the caller's, the
// owners', CLI sessions or sessions in another organization, whatever the role
// there. A Bearer caller has no cookie session to keep.
func TestSSOEnforcedEndsSessions(t *testing.T) {
	s := newCLIStand(t)
	acme, other := seedOrg(t, s.pool, "Acme"), seedOrg(t, s.pool, "Other")
	seedProvider(t, s.pool, acme, "Corp", true)
	alice := seedUser(t, s.pool, acme, "alice", principal.RoleOwner)
	bob := seedUser(t, s.pool, acme, "bob", principal.RoleAdmin)
	carol := seedUser(t, s.pool, acme, "carol", principal.RoleMember)
	dave := seedUser(t, s.pool, other, "dave", principal.RoleMember)
	join(t, s.pool, other, carol, principal.RoleOwner) // an owner only there
	join(t, s.pool, other, bob, principal.RoleMember)
	ctx, caller := loginCtx(t, s.svc, "bob")
	s.cliLogin(t, acme, carol)
	kept := map[string]string{"the caller": caller, "the caller in Other": sessionIn(t, s.svc, s.pool, bob, other), "an owner": sessionIn(t, s.svc, s.pool, alice, acme),
		"carol in Other": sessionIn(t, s.svc, s.pool, carol, other), "dave in Other": sessionIn(t, s.svc, s.pool, dave, other)}
	ended := map[string]string{"carol": sessionIn(t, s.svc, s.pool, carol, acme), "another session of the caller": sessionIn(t, s.svc, s.pool, bob, acme)}
	live := func(token string) bool { return liveSession(t, s.svc, token) }
	p, err := principal.Require(ctx)
	require.NoError(t, err)

	_, err = s.svc.UpdateSettings(ctx, p, OrgSettings{MaskOutput: "all"}, []string{"mask_output"})
	require.NoError(t, err)
	for name, token := range ended {
		require.True(t, live(token), "positive control: another setting ends no session: %s", name)
	}

	require.NoError(t, setSSO(ctx, s.svc, true))
	for name, token := range ended {
		assert.False(t, live(token), name)
	}
	for name, token := range kept {
		assert.True(t, live(token), name)
	}
	assert.Equal(t, map[[2]uuid.UUID]string{{carol, acme}: ""}, cliRevokes(t, s.pool), "CLI sessions live until they expire")

	again := sessionIn(t, s.svc, s.pool, carol, acme) // as her IdP login opens it
	require.NoError(t, setSSO(ctx, s.svc, true))
	assert.True(t, live(again), "a setting that is on already ends nothing")
	require.NoError(t, setSSO(ctx, s.svc, false))
	assert.True(t, live(again), "turning it off ends nothing")

	bearer, _, err := s.svc.authenticateBearer(ctx, s.prov, "Bearer "+s.cliLogin(t, acme, bob).AccessToken)
	require.NoError(t, err)
	require.NoError(t, setSSO(principal.With(ctx, bearer), s.svc, true))
	assert.False(t, live(caller), "the cookie session of a Bearer caller")
	delete(kept, "the caller")
	for name, token := range kept {
		assert.True(t, live(token), name+" after the Bearer caller")
	}
}

// TestSSOEnforcedWithoutIdP: the last identity provider may go while the
// setting is on: it stays on, other settings can be saved, and an owner turns
// it off but not on again.
func TestSSOEnforcedWithoutIdP(t *testing.T) {
	for name, lose := range map[string]func(conn orgConnectorFake, pool *pgxpool.Pool, org uuid.UUID) error{
		"disabled": func(_ orgConnectorFake, pool *pgxpool.Pool, _ uuid.UUID) error {
			_, err := pool.Exec(context.Background(), "UPDATE idp_oidc SET enabled = false")
			return err
		},
		"deleted": func(_ orgConnectorFake, pool *pgxpool.Pool, _ uuid.UUID) error {
			_, err := pool.Exec(context.Background(), "DELETE FROM idp_oidc")
			return err
		},
		"unlicensed": func(conn orgConnectorFake, _ *pgxpool.Pool, org uuid.UUID) error {
			delete(conn.byOrg, org)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, pool, _ := newTestService(t)
			org := seedOrg(t, pool, "Acme")
			seedUser(t, pool, org, "alice", principal.RoleOwner)
			ctx, _ := loginCtx(t, svc, "alice")
			conn := orgConnectorFake{&formConnectorFake{kind: "saml"}, map[uuid.UUID][]sdk.IdPInfo{}}
			require.NoError(t, svc.cfg.Connectors.Add(conn))
			if name == "unlicensed" {
				conn.byOrg[org] = []sdk.IdPInfo{{ID: uuid.New(), Name: "Corp"}}
			} else {
				seedProvider(t, pool, org, "Corp", true)
			}
			require.NoError(t, setSSO(ctx, svc, true))

			require.NoError(t, lose(conn, pool, org))
			p, err := principal.Require(ctx)
			require.NoError(t, err)
			got, err := svc.UpdateSettings(ctx, p, OrgSettings{MaskOutput: "all"}, []string{"mask_output"})
			require.NoError(t, err, "other settings can be saved")
			assert.True(t, got.SSOEnforced, "the setting stays on")
			ctx, _ = loginCtx(t, svc, "alice")
			require.NoError(t, setSSO(ctx, svc, false), "an owner signs in with the password and turns it off")
			assert.False(t, ssoEnforced(t, pool, org))
			assertNeedsProvider(t, setSSO(ctx, svc, true), "not on again")
		})
	}
}

// acceptNew accepts the invitation raw as the new user login.
func acceptNew(svc *Service, raw, login string) (string, error) {
	return svc.AcceptInvite(context.Background(), AcceptInput{Token: raw, Login: login, Name: login, Password: testPassword}, "test")
}

// TestAcceptInviteSSOEnforcedNoSession: an invitation to an organization that
// enforces SSO makes the member but opens a session only for an owner.
func TestAcceptInviteSSOEnforcedNoSession(t *testing.T) {
	svc, pool, q := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedProvider(t, pool, org, "Corp", true)
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	zoe := seedUser(t, pool, seedOrg(t, pool, "Other"), "zoe", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")
	token, err := acceptNew(svc, invite(ctx, t, svc, q, "before@example.com", principal.RoleMember), "before")
	require.NoError(t, err)
	require.NotEmpty(t, token, "positive control: the setting is off")

	require.NoError(t, setSSO(ctx, svc, true))
	for login, tc := range map[string]struct {
		role    string
		session bool
	}{"mem": {principal.RoleMember, false}, "adm": {principal.RoleAdmin, false}, "own": {principal.RoleOwner, true}, "zoe": {principal.RoleMember, false}} {
		token, err := acceptNew(svc, invite(ctx, t, svc, q, login+"@example.com", tc.role), login)
		require.NoError(t, err, login)
		assert.Equal(t, tc.session, token != "", login)
		assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM membership m JOIN users u ON u.id = m.user_id
			WHERE m.org_id = $1 AND u.login = $2 AND m.role = $3`, org, login, tc.role), login+" is a member")
		want := 0
		if tc.session {
			want = 1
		}
		assert.Equal(t, want, count(t, pool, "SELECT count(*) FROM user_session s JOIN users u ON u.id = s.user_id WHERE u.login = $1", login), login)
	}
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM audit_event WHERE action = 'member.accept' AND actor_user_id = $1", zoe))
}

// TestSSOEnforcedDuringAcceptInvite: an invitation accepted while the setting
// is being turned on leaves no session, whichever of the two commits first.
func TestSSOEnforcedDuringAcceptInvite(t *testing.T) {
	svc, pool, q := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedProvider(t, pool, org, "Corp", true)
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	carol := seedUser(t, pool, org, "carol", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")
	raw := invite(ctx, t, svc, q, "bob@example.com", principal.RoleMember)
	none := func(pgx.Tx) error { return nil }

	var token string
	require.NoError(t, lockedDuring(t, pool, func() (err error) { token, err = acceptNew(svc, raw, "bob"); return err }, "",
		lock("UPDATE org_setting SET sso_enforced = true WHERE org_id = $1", org), none))
	assert.Empty(t, token, "the acceptance waits for the setting")
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM membership m JOIN users u ON u.id = m.user_id WHERE u.login = 'bob'"))

	require.NoError(t, setSSO(ctx, svc, false))
	sessions := func() int { return count(t, pool, "SELECT count(*) FROM user_session WHERE user_id = $1", carol) }
	require.NoError(t, lockedDuring(t, pool, func() error { return setSSO(ctx, svc, true) }, "",
		func(tx pgx.Tx) error { // the session as AcceptInvite opens it
			raw, err := svc.inviteSession(t.Context(), newStore(tx), carol, tokenClaims{OrgID: &org, Role: principal.RoleMember}, "test")
			if raw == "" {
				return errors.Join(err, errors.New("no session"))
			}
			return err
		}, none))
	assert.Zero(t, sessions(), "the setting waits for the session and ends it")
}
