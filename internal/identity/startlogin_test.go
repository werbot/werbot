package identity

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// passwordOnly is the answer of StartLogin for an email no organization answers for.
var passwordOnly = []LoginMethod{{Kind: "password"}}

func oidcMethod(id uuid.UUID, name string) LoginMethod {
	return LoginMethod{Kind: "sso", IdPID: id, Name: name, IdPKind: "oidc"}
}

// startLogin is StartLogin of email, which must not fail.
func startLogin(t *testing.T, svc *Service, email string) []LoginMethod {
	t.Helper()
	got, err := svc.StartLogin(context.Background(), email)
	require.NoError(t, err, email)
	return got
}

// enforceSSO writes sso_enforced of org past the check for a provider.
func enforceSSO(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, on bool) {
	t.Helper()
	_, err := pool.Exec(context.Background(), "UPDATE org_setting SET sso_enforced = $1 WHERE org_id = $2", on, org)
	require.NoError(t, err)
}

// TestStartLoginUniform: every address of a domain gets one answer, whether it
// has no account, a password, a second factor, no password, a disabled or no
// membership, and whoever verified the domain.
func TestStartLoginUniform(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	corp := seedProvider(t, pool, a, "Corp", true)
	seedProvider(t, pool, b, "Other", true)
	seedUser(t, pool, a, "plain", principal.RoleMember)
	seedUser(t, pool, a, "owner", principal.RoleOwner)
	join(t, pool, a, seedUser(t, pool, b, "both", principal.RoleMember), principal.RoleMember)
	dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, seedUser(t, pool, a, "factor", principal.RoleMember))
	disable(t, pool, a, seedUser(t, pool, a, "disabled", principal.RoleMember))
	_, err := pool.Exec(t.Context(), "UPDATE users SET password_hash = '' WHERE id = $1", seedUser(t, pool, b, "nopassword", principal.RoleMember))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), "DELETE FROM membership WHERE user_id = $1", seedUser(t, pool, b, "nowhere", principal.RoleMember))
	require.NoError(t, err)
	same := func(want []LoginMethod, why string) {
		t.Helper()
		for _, login := range []string{"unknown", "plain", "owner", "both", "factor", "disabled", "nopassword", "nowhere", " Plain"} {
			assert.Equal(t, want, startLogin(t, svc, login+"@example.com"), "%s: %s", why, login)
		}
	}

	same(passwordOnly, "nobody verified the domain")
	verifyDomain(t, pool, a, "example.com")
	same([]LoginMethod{oidcMethod(corp, "Corp"), {Kind: "password"}}, "A verified it")
	enforceSSO(t, pool, a, true)
	same([]LoginMethod{oidcMethod(corp, "Corp")}, "A enforces SSO")
}

// TestStartLoginDoesNotReadUsers: StartLogin answers while its roles may read
// nothing but the organizations, their domains, settings and providers and the
// rate counters, so neither the answer nor the work can depend on an account.
func TestStartLoginDoesNotReadUsers(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a := seedOrg(t, pool, "A")
	seedOrg(t, pool, "B")
	corp := seedProvider(t, pool, a, "Corp", true)
	seedUser(t, pool, a, "alice", principal.RoleMember)
	verifyDomain(t, pool, a, "example.com")
	dbtest.OwnerPool(t, pool) // before the revoke
	for _, q := range []string{"REVOKE SELECT ON ALL TABLES IN SCHEMA public FROM werbot_app, werbot_system",
		"GRANT SELECT ON organization, org_domain, org_setting, idp_oidc, rate_limit TO werbot_app, werbot_system"} {
		_, err := dbtest.OwnerPool(t, pool).Exec(t.Context(), q)
		require.NoError(t, err)
	}

	_, err := svc.Login(t.Context(), "alice@example.com", testPassword, "test")
	require.ErrorContains(t, err, "permission denied for table", "control: Login reads the user")
	for _, email := range []string{"alice@example.com", "unknown@example.com"} {
		assert.Equal(t, []LoginMethod{oidcMethod(corp, "Corp"), {Kind: "password"}}, startLogin(t, svc, email), email)
	}
	assert.Equal(t, passwordOnly, startLogin(t, svc, "alice@other.example.test"))
}

// TestStartLoginVerifiedDomainSSO: with several organizations only the one that
// verified the exact domain of the email offers its enabled providers.
func TestStartLoginVerifiedDomainSSO(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	corp := seedProvider(t, pool, a, "Corp", true)
	seedProvider(t, pool, a, "Off", false)
	foreign := seedProvider(t, pool, b, "Foreign", true)
	addDomain(t, pool, a, "corp.example.test")
	assert.Equal(t, passwordOnly, startLogin(t, svc, "bob@corp.example.test"), "a claim")
	verifyDomain(t, pool, b, "b.example.test")
	_, err := pool.Exec(t.Context(), "UPDATE org_domain SET verified_at = now() WHERE org_id = $1", a)
	require.NoError(t, err)

	want := []LoginMethod{oidcMethod(corp, "Corp"), {Kind: "password"}}
	for _, email := range []string{"bob@corp.example.test", " Bob@Corp.Example.Test ", "bob@corp.example.test."} {
		assert.Equal(t, want, startLogin(t, svc, email), email)
	}
	assert.Equal(t, []LoginMethod{oidcMethod(foreign, "Foreign"), {Kind: "password"}}, startLogin(t, svc, "bob@b.example.test"))
	for _, email := range []string{"bob@sub.corp.example.test", "bob@example.test", "bob@free.example.test"} {
		assert.Equal(t, passwordOnly, startLogin(t, svc, email), email)
	}
	_, err = pool.Exec(t.Context(), "UPDATE idp_oidc SET enabled = false WHERE id = $1", corp)
	require.NoError(t, err)
	assert.Equal(t, passwordOnly, startLogin(t, svc, "bob@corp.example.test"), "the provider is disabled")
}

// TestStartLoginSingleOrgOffersIdPs: the only organization needs no domain; a
// second one ends that.
func TestStartLoginSingleOrgOffersIdPs(t *testing.T) {
	svc, pool, _ := newTestService(t)
	assert.Equal(t, passwordOnly, startLogin(t, svc, "bob@example.com"), "no organization yet")
	org := seedOrg(t, pool, "Acme")
	assert.Equal(t, passwordOnly, startLogin(t, svc, "bob@example.com"), "no provider")
	corp := seedProvider(t, pool, org, "Corp", true)
	want := []LoginMethod{oidcMethod(corp, "Corp"), {Kind: "password"}}
	assert.Equal(t, want, startLogin(t, svc, "bob@example.com"))
	enforceSSO(t, pool, org, true)
	assert.Equal(t, want[:1], startLogin(t, svc, "bob@example.com"), "with sso_enforced")
	seedOrg(t, pool, "Other")
	assert.Equal(t, passwordOnly, startLogin(t, svc, "bob@example.com"))
}

// TestStartLoginConnectorIdP: a connector's providers are offered with their
// kind and form flag; a connector that fails is logged without the address and
// changes nothing for one address only.
func TestStartLoginConnectorIdP(t *testing.T) {
	svc, pool, _ := newTestService(t)
	var logs bytes.Buffer
	svc.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	org := seedOrg(t, pool, "Acme")
	ldap := directory(org, uuid.New())
	require.NoError(t, svc.cfg.Connectors.Add(ldap))
	saml := &formConnectorFake{kind: "saml", idps: []sdk.IdPInfo{{ID: uuid.New(), Name: "Entra"}}}
	require.NoError(t, svc.cfg.Connectors.Add(saml))
	seedUser(t, pool, org, "alice", principal.RoleMember)
	enforceSSO(t, pool, org, true)
	form := LoginMethod{Kind: "sso", IdPID: ldap.idps[0].ID, Name: "Directory", IdPKind: "ldap", Password: true}
	redirect := LoginMethod{Kind: "sso", IdPID: saml.idps[0].ID, Name: "Entra", IdPKind: "saml"}
	same := func(want []LoginMethod, why string) {
		t.Helper()
		for _, login := range []string{"alice", "unknown"} {
			assert.Equal(t, want, startLogin(t, svc, login+"@example.com"), "%s: %s", why, login)
		}
	}

	same([]LoginMethod{form, redirect}, "both answer")
	require.Empty(t, logs.String())
	saml.listErr = errors.New("saml: store down")
	same([]LoginMethod{form}, "one fails")
	ldap.listErr = errors.New("ldap: store down")
	same(passwordOnly, "both fail: an owner can still sign in")
	assert.Contains(t, logs.String(), "identity provider list failed")
	assert.NotContains(t, logs.String(), "example.com")
}

// TestStartLoginRateLimited: the steps of an IP share LoginPerIP a minute with
// Login, for any email.
func TestStartLoginRateLimited(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	dbtest.OneRateWindow(t, pool)
	ctx := ipCtx("203.0.113.40")
	_, err := svc.Login(ctx, "alice@example.com", testPassword, "test")
	require.NoError(t, err)
	for i := range LoginPerIP - 1 {
		_, err := svc.StartLogin(ctx, uuid.NewString()+"@example.com")
		require.NoError(t, err, i)
	}
	for _, email := range []string{"alice@example.com", "unknown@example.com"} {
		_, err = svc.StartLogin(ctx, email)
		require.ErrorIs(t, err, apperr.ErrResourceExhausted, email)
		assert.EqualError(t, err, "too many requests")
	}
	_, err = svc.StartLogin(ipCtx("203.0.113.41"), "alice@example.com")
	assert.NoError(t, err, "another IP")
}

// TestStartLoginPublic: the procedure needs no session, sets no cookie and
// answers the fields of every method.
func TestStartLoginPublic(t *testing.T) {
	ldapID := uuid.New()
	svc, client, org := newConnectorService(t, func(org uuid.UUID) sdk.AuthConnector { return directory(org, ldapID) })
	corp := seedProvider(t, sysOf(t, svc), org, "Corp", true)

	res, err := client.StartLogin(t.Context(), connect.NewRequest(&werbotv1.StartLoginRequest{Email: "bob@example.com"}))
	require.NoError(t, err)
	assert.Empty(t, res.Header().Get("Set-Cookie"))
	got := make([][]any, 0, 3)
	for _, m := range res.Msg.GetMethods() {
		got = append(got, []any{m.GetKind(), m.GetIdpId(), m.GetName(), m.GetIdpKind(), m.GetPassword()})
	}
	assert.Equal(t, [][]any{{"sso", corp.String(), "Corp", "oidc", false}, {"sso", ldapID.String(), "Directory", "ldap", true},
		{"password", "", "", "", false}}, got)
}

// listProviders are the names ListIdentityProviders answers in ctx.
func listProviders(ctx context.Context, t *testing.T, svc *Service) (names []string) {
	t.Helper()
	res, err := NewHandler(svc).ListIdentityProviders(ctx, connect.NewRequest(&werbotv1.AuthServiceListIdentityProvidersRequest{}))
	require.NoError(t, err)
	for _, p := range res.Msg.GetProviders() {
		names = append(names, p.GetName())
	}
	return names
}

// TestListIdentityProvidersHiddenWithManyOrgs: without a session the providers
// are listed only while there is one organization.
func TestListIdentityProvidersHiddenWithManyOrgs(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedProvider(t, pool, seedOrg(t, pool, "A"), "Corp", true)
	assert.Equal(t, []string{"Corp"}, listProviders(t.Context(), t, svc), "control: one organization")
	b := seedOrg(t, pool, "B")
	assert.Empty(t, listProviders(t.Context(), t, svc))
	verifyDomain(t, pool, b, "example.com")
	assert.Empty(t, listProviders(t.Context(), t, svc), "whatever domain is verified")
}

// TestListIdentityProvidersOwnOrganization: a signed-in caller sees the
// providers of the organization of the session, whatever the role.
func TestListIdentityProvidersOwnOrganization(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	seedProvider(t, pool, a, "Corp", true)
	seedProvider(t, pool, a, "Off", false)
	seedProvider(t, pool, b, "Other", true)
	seedUser(t, pool, a, "alice", principal.RoleOwner)
	seedUser(t, pool, b, "bob", principal.RoleMember)
	for login, want := range map[string][]string{"alice": {"Corp"}, "bob": {"Other"}} {
		ctx, _ := loginCtx(t, svc, login)
		assert.Equal(t, want, listProviders(ctx, t, svc), login)
	}
}
