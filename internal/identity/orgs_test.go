package identity

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// switchTo opens org from the session of token and returns the new token.
func switchTo(t *testing.T, svc *Service, token string, org uuid.UUID) (string, error) {
	t.Helper()
	return svc.SwitchOrganization(principal.With(t.Context(), sessionOf(t, svc, token)), org, "test")
}

// orgStand is alice, a member of Acme (her session there is token) and, with
// role, of Other, which has an identity provider.
type orgStand struct {
	cliStand
	acme, other, alice uuid.UUID
	token              string
}

func newOrgStand(t *testing.T, role string) orgStand {
	t.Helper()
	s := orgStand{cliStand: newCLIStand(t)}
	s.acme, s.other = seedOrg(t, s.pool, "Acme"), seedOrg(t, s.pool, "Other")
	s.alice = seedUser(t, s.pool, s.acme, "alice", principal.RoleMember)
	join(t, s.pool, s.other, s.alice, role)
	seedProvider(t, s.pool, s.other, "Corp", true)
	s.token = sessionIn(t, s.svc, s.pool, s.alice, s.acme)
	return s
}

// TestListMyOrganizations: the enabled memberships by name with the role; the
// identity providers only where the role must use them; a browser and a CLI
// token get the same answer. Whether the caller may create an organization
// follows the setting of the installation, except for an instance admin.
func TestListMyOrganizations(t *testing.T) {
	s := newCLIStand(t)
	acme := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, acme, "alice", principal.RoleOwner)
	orgs := map[string]uuid.UUID{"Acme": acme}
	for name, o := range map[string]struct {
		role string
		sso  bool
	}{
		"Delta": {principal.RoleAdmin, false}, "Corp": {principal.RoleOwner, true}, "Beta": {principal.RoleMember, true},
		"Echo, disabled": {principal.RoleMember, false}, "Foreign": {},
	} {
		orgs[name] = seedOrg(t, s.pool, name)
		if o.role != "" {
			join(t, s.pool, orgs[name], alice, o.role)
		}
		enforceSSO(t, s.pool, orgs[name], o.sso)
	}
	disable(t, s.pool, orgs["Echo, disabled"], alice)
	seedUser(t, s.pool, orgs["Foreign"], "bob", principal.RoleOwner)
	idp := seedProvider(t, s.pool, orgs["Beta"], "Login", true)
	seedProvider(t, s.pool, orgs["Corp"], "Corp login", true)
	seedProvider(t, s.pool, orgs["Delta"], "Delta login", true)

	want := []MyOrganization{
		{ID: acme, Name: "Acme", Role: principal.RoleOwner, State: "active"},
		{ID: orgs["Beta"], Name: "Beta", Role: principal.RoleMember, State: "active",
			SSOMethods: []LoginMethod{{Kind: "sso", IdPID: idp, Name: "Login", IdPKind: "oidc"}}},
		{ID: orgs["Corp"], Name: "Corp", Role: principal.RoleOwner, State: "active"},
		{ID: orgs["Delta"], Name: "Delta", Role: principal.RoleAdmin, State: "active"},
	}
	browser := sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, alice, acme))
	cli, ok := whoami(t, s.srv, bearerHeader(s.cliLogin(t, acme, alice).AccessToken))
	require.True(t, ok)
	check := func(p principal.Principal, create bool, why string) {
		t.Helper()
		got, err := s.svc.ListMyOrganizations(principal.With(t.Context(), p))
		require.NoError(t, err, why)
		assert.Equal(t, MyOrganizations{Organizations: want, CanCreate: create}, got, why)
	}
	check(browser, false, "browser")
	check(cli, false, "CLI")
	browser.InstanceAdmin = true
	check(browser, true, "instance admin")
	_, err := s.pool.Exec(t.Context(), "UPDATE installation SET org_creation = 'users'")
	require.NoError(t, err)
	check(cli, true, "every user")

	res, err := s.auth().ListMyOrganizations(t.Context(), cookieReq(&werbotv1.ListMyOrganizationsRequest{}, sessionIn(t, s.svc, s.pool, alice, acme)))
	require.NoError(t, err)
	assert.True(t, res.Msg.GetCanCreateOrganization())
	assert.False(t, res.Msg.GetRestricted())
	require.Len(t, res.Msg.GetOrganizations(), len(want))
	beta := res.Msg.GetOrganizations()[1]
	assert.Equal(t, []string{orgs["Beta"].String(), "Beta", "ROLE_MEMBER", "active"}, []string{beta.GetId(), beta.GetName(), beta.GetRole().String(), beta.GetState()})
	require.Len(t, beta.GetSsoMethods(), 1)
	assert.Equal(t, idp.String(), beta.GetSsoMethods()[0].GetIdpId())

	_, err = s.auth().ListMyOrganizations(t.Context(), connect.NewRequest(&werbotv1.ListMyOrganizationsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

// TestSwitchOrganization: the answer sets the cookie of a session in the other
// organization, with the attributes a login gives it, and the organization gets
// the sign-in in its audit log. The current organization changes nothing.
func TestSwitchOrganization(t *testing.T) {
	s := newOrgStand(t, principal.RoleAdmin)
	before := loginAudits(t, s.pool)
	call := func(token string, org uuid.UUID) []string {
		t.Helper()
		res, err := s.auth().SwitchOrganization(t.Context(), cookieReq(&werbotv1.SwitchOrganizationRequest{OrgId: org.String()}, token))
		require.NoError(t, err)
		return res.Header().Values("Set-Cookie")
	}
	require.Empty(t, call(s.token, s.acme), "the current organization")
	require.True(t, liveSession(t, s.svc, s.token))
	require.Equal(t, before, loginAudits(t, s.pool))

	// Not used for a while: the middleware sets the old cookie again, first.
	_, err := s.pool.Exec(t.Context(), "UPDATE user_session SET last_seen_at = now() - interval '2 minutes'")
	require.NoError(t, err)
	set := call(s.token, s.other)
	require.Len(t, set, 2)
	got, err := http.ParseSetCookie(set[1])
	require.NoError(t, err)
	p := sessionOf(t, s.svc, got.Value)
	assert.Equal(t, []any{s.alice, s.other, principal.RoleAdmin, false, (*time.Time)(nil)}, []any{p.UserID, p.OrgID, p.Role, p.IdPBound, p.MFAAt})

	attributes := func(c *http.Cookie) string { return strings.ReplaceAll(c.Raw, c.Value, "") }
	require.Contains(t, attributes(got), "Max-Age=604800")
	assert.Equal(t, attributes(login(t, s.auth())), attributes(got), "as at a login")
	assert.Equal(t, 1, count(t, s.pool, `SELECT count(*) FROM audit_event WHERE action = 'auth.login' AND org_id = $1
		AND actor_user_id = $2 AND data = '{"method": "switch"}'`, s.other, s.alice))
	assert.Zero(t, count(t, s.pool, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND data->>'method' = 'switch'`, s.acme))
}

// TestSwitchRevokesOldSession: the old cookie is refused at once, by another
// replica too; the other sessions of the user stay.
func TestSwitchRevokesOldSession(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	second := sessionIn(t, s.svc, s.pool, s.alice, s.acme)
	s.cliLogin(t, s.acme, s.alice)
	cfg := s.svc.cfg
	cfg.Metrics = nil
	replica := New(s.svc.pool, s.q, cfg)
	require.True(t, liveSession(t, replica, s.token), "control")

	token, err := switchTo(t, s.svc, s.token, s.other)
	require.NoError(t, err)
	assert.False(t, liveSession(t, s.svc, s.token))
	assert.False(t, liveSession(t, replica, s.token))
	assert.True(t, liveSession(t, replica, token))
	assert.True(t, liveSession(t, s.svc, second))
	assert.Equal(t, 2, sessionsOf(t, s.pool, s.alice))
	assert.Equal(t, map[[2]uuid.UUID]string{{s.alice, s.acme}: ""}, cliRevokes(t, s.pool), "the CLI session")
}

// TestSwitchToForeignOrgNotFound: an organization of others and one that does
// not exist get one answer, and the session goes on.
func TestSwitchToForeignOrgNotFound(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	foreign := seedOrg(t, s.pool, "Foreign")
	for name, org := range map[string]uuid.UUID{"foreign": foreign, "unknown": uuid.New()} {
		_, err := s.auth().SwitchOrganization(t.Context(), cookieReq(&werbotv1.SwitchOrganizationRequest{OrgId: org.String()}, s.token))
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), name)
		assert.EqualError(t, err, "not_found: organization not found: not found", name)
	}
	assert.Equal(t, s.acme, sessionOf(t, s.svc, s.token).OrgID)
	assert.Equal(t, 1, sessionsOf(t, s.pool, s.alice))

	join(t, s.pool, foreign, s.alice, principal.RoleMember)
	_, err := switchTo(t, s.svc, s.token, foreign)
	require.NoError(t, err, "control: a member opens it")
}

// refusedSwitch checks that the switch to Other is refused with want and
// leaves the session of alice as it was.
func (s orgStand) refusedSwitch(t *testing.T, want error, text string) {
	t.Helper()
	token, err := switchTo(t, s.svc, s.token, s.other)
	require.ErrorIs(t, err, want)
	require.ErrorContains(t, err, text)
	assert.Empty(t, token)
	assert.Equal(t, s.acme, sessionOf(t, s.svc, s.token).OrgID)
	assert.Equal(t, 1, sessionsOf(t, s.pool, s.alice))
}

// TestSwitchRequiresSSO: an organization that enforces SSO opens only to its
// owners; the list tells the others how to sign in.
func TestSwitchRequiresSSO(t *testing.T) {
	for _, role := range []string{principal.RoleMember, principal.RoleAdmin} {
		s := newOrgStand(t, role)
		enforceSSO(t, s.pool, s.other, true)
		s.refusedSwitch(t, ErrSSORequired, "organization requires sso")
		require.ErrorIs(t, ErrSSORequired, apperr.ErrFailedPrecondition)
		mine, err := s.svc.ListMyOrganizations(principal.With(t.Context(), sessionOf(t, s.svc, s.token)))
		require.NoError(t, err)
		require.Len(t, mine.Organizations, 2)
		assert.Empty(t, mine.Organizations[0].SSOMethods)
		assert.Len(t, mine.Organizations[1].SSOMethods, 1)

		enforceSSO(t, s.pool, s.other, false)
		_, err = switchTo(t, s.svc, s.token, s.other)
		require.NoError(t, err, "control: with the setting off")
	}
	s := newOrgStand(t, principal.RoleOwner)
	enforceSSO(t, s.pool, s.other, true)
	_, err := switchTo(t, s.svc, s.token, s.other)
	require.NoError(t, err, "an owner")
}

// TestSwitchRequiresMFA: a user with a second factor switches after a step-up;
// the new session keeps the time of it and does not count as a new one.
func TestSwitchRequiresMFA(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	secret := dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, s.alice)
	s.refusedSwitch(t, ErrSwitchMFARequired, "mfa required")
	require.ErrorIs(t, ErrSwitchMFARequired, apperr.ErrFailedPrecondition)

	p := sessionOf(t, s.svc, s.token)
	require.NoError(t, s.svc.CompleteStepUp(principal.With(t.Context(), p), p, MFAProof{TOTP: codeAt(t, secret, currentStep())}))
	_, err := s.pool.Exec(t.Context(), "UPDATE user_session SET mfa_at = mfa_at - interval '1 hour'")
	require.NoError(t, err)
	want := sessionOf(t, s.svc, s.token).MFAAt
	require.NotNil(t, want)
	token, err := switchTo(t, s.svc, s.token, s.other)
	require.NoError(t, err)
	got := sessionOf(t, s.svc, token).MFAAt
	require.NotNil(t, got)
	assert.True(t, want.Equal(*got), "%v, want %v", got, want)
	_, err = switchTo(t, s.svc, token, s.acme)
	require.NoError(t, err, "and back")
}

// TestSwitchBearerDenied: a CLI token names one organization for its life.
func TestSwitchBearerDenied(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	cli := s.cliLogin(t, s.acme, s.alice).AccessToken
	for name, org := range map[string]uuid.UUID{"another": s.other, "its own": s.acme} {
		_, err := s.auth().SwitchOrganization(t.Context(), bearer(&werbotv1.SwitchOrganizationRequest{OrgId: org.String()}, cli))
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), name)
		assert.ErrorContains(t, err, "cookie session required", name)
	}
	_, err := s.auth().SwitchOrganization(t.Context(), connect.NewRequest(&werbotv1.SwitchOrganizationRequest{OrgId: s.other.String()}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	assert.Equal(t, 1, sessionsOf(t, s.pool, s.alice))
	_, err = switchTo(t, s.svc, s.token, s.other)
	require.NoError(t, err, "control: the browser session of the same user")
}

// TestSwitchDisabledMembership: a disabled member stays out until reactivated.
func TestSwitchDisabledMembership(t *testing.T) {
	s := newOrgStand(t, principal.RoleOwner)
	disable(t, s.pool, s.other, s.alice)
	s.refusedSwitch(t, ErrMembershipDisabled, "membership disabled")
	_, err := s.pool.Exec(t.Context(), "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1", s.other)
	require.NoError(t, err)
	_, err = switchTo(t, s.svc, s.token, s.other)
	require.NoError(t, err, "control: an enabled one")
}
