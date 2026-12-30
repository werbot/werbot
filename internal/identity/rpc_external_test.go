package identity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

func loginExternal(client werbotv1connect.AuthServiceClient, idpID uuid.UUID, login, password string) (*connect.Response[werbotv1.LoginExternalResponse], error) {
	return client.LoginExternal(context.Background(), connect.NewRequest(&werbotv1.LoginExternalRequest{
		IdpId: idpID.String(), Login: login, Password: password}))
}

func TestListIdentityProvidersMerged(t *testing.T) {
	samlID, ldapID := uuid.MustParse("00000000-0000-7000-8000-000000000001"), uuid.MustParse("00000000-0000-7000-8000-000000000002")
	saml := func(uuid.UUID) sdk.AuthConnector { // answers a foreign kind: the core sets its own
		return &formConnectorFake{kind: "saml", idps: []sdk.IdPInfo{{ID: samlID, Name: "Corp", Kind: "oidc"}}}
	}
	ldap := func(org uuid.UUID) sdk.AuthConnector {
		c := directory(org, ldapID)
		c.idps[0].Name = "Corp"
		return c
	}
	svc, client, org := newConnectorService(t, saml, ldap)
	oidc := seedProvider(t, sysOf(t, svc), org, "Azure", true)
	seedProvider(t, sysOf(t, svc), org, "Old", false)

	res, err := client.ListIdentityProviders(context.Background(), connect.NewRequest(&werbotv1.AuthServiceListIdentityProvidersRequest{}))
	require.NoError(t, err, "no session needed")
	got := make([]string, 0, 3)
	for _, p := range res.Msg.GetProviders() {
		got = append(got, fmt.Sprintf("%s %s %s %t", p.GetName(), p.GetId(), p.GetKind(), p.GetPassword()))
	}
	assert.Equal(t, []string{
		"Azure " + oidc.String() + " oidc false",
		"Corp " + samlID.String() + " saml false", // same name: by id, not by kind
		"Corp " + ldapID.String() + " ldap true",
	}, got, "the disabled OIDC IdP is not listed")
}

func TestLoginExternal(t *testing.T) {
	idpID := uuid.New()
	svc, client, _ := newConnectorService(t, func(org uuid.UUID) sdk.AuthConnector { return directory(org, idpID) })
	alice := userID(t, svc, "alice")

	res, err := loginExternal(client, idpID, "alice", testPassword)
	require.NoError(t, err)
	assert.False(t, res.Msg.GetMfaRequired())
	c, err := http.ParseSetCookie(res.Header().Get("Set-Cookie"))
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(context.Background(), c.Value)
	require.NoError(t, err)
	assert.Equal(t, alice, p.UserID)
	assert.Equal(t, map[string]any{"idp_id": idpID.String(), "method": "ldap"}, lastLoginData(t, sysOf(t, svc)))

	secret := dbtest.Fixture{}.TOTP(t, svc.pool, svc.cfg.Box, alice)
	before := sessionsOf(t, sysOf(t, svc), alice)
	res, err = loginExternal(client, idpID, "alice", testPassword)
	require.NoError(t, err)
	assert.True(t, res.Msg.GetMfaRequired())
	assert.Equal(t, []string{"totp"}, res.Msg.GetMethods())
	assert.Empty(t, res.Header().Get("Set-Cookie"), "no session before the second factor")
	assert.Equal(t, before, sessionsOf(t, sysOf(t, svc), alice))
	done, err := client.CompleteMFA(context.Background(), connect.NewRequest(&werbotv1.CompleteMFARequest{
		MfaToken: res.Msg.GetMfaToken(), Proof: &werbotv1.CompleteMFARequest_TotpCode{TotpCode: codeAt(t, secret, currentStep())}}))
	require.NoError(t, err)
	assert.Contains(t, done.Header().Get("Set-Cookie"), "__Host-werbot_session=")
	assert.Equal(t, before+1, sessionsOf(t, sysOf(t, svc), alice))
	assert.Equal(t, map[string]any{"idp_id": idpID.String(), "method": "ldap", "mfa": "totp"}, lastLoginData(t, sysOf(t, svc)))
}

func TestLoginExternalUniformError(t *testing.T) {
	dbtest.FreshRateWindow()
	idpID := uuid.New()
	svc, client, _ := newConnectorService(t, func(org uuid.UUID) sdk.AuthConnector { return directory(org, idpID) })
	var logs bytes.Buffer
	svc.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	_, err := loginExternal(client, idpID, "alice", testPassword)
	require.NoError(t, err, "control: valid credentials")
	for _, in := range [][2]string{{"mallory", testPassword}, {"alice", "wrong password"}, {"nobody", "wrong password"}} {
		_, err := loginExternal(client, idpID, in[0], in[1])
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), in[0])
		assert.Equal(t, "unauthenticated: invalid credentials: unauthenticated", err.Error(), in[0])
	}
	assert.Empty(t, logs.String(), "refused credentials are no failure of the IdP")

	conn, _ := svc.Connector("ldap")
	conn.(*formConnectorFake).password = func(string, string) (IdPRef, ExternalIdentity, error) {
		return IdPRef{}, ExternalIdentity{}, fmt.Errorf("feature not licensed: %w", apperr.ErrPermissionDenied)
	}
	_, err = loginExternal(client, idpID, "alice", testPassword)
	assert.Equal(t, "not_found: identity provider not found: not found", err.Error(), "an unlicensed connector is hidden")
	assert.Empty(t, logs.String())

	conn.(*formConnectorFake).password = func(string, string) (IdPRef, ExternalIdentity, error) {
		return IdPRef{}, ExternalIdentity{}, errors.New("ldap: dial: connection refused")
	}
	_, err = loginExternal(client, idpID, "alice", testPassword)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	assert.Equal(t, "unavailable: identity provider unavailable: unavailable", err.Error())
	assert.Contains(t, logs.String(), "external login failed")
	assert.Contains(t, logs.String(), "connection refused")
	assert.NotContains(t, logs.String(), testPassword)
	assert.NotContains(t, logs.String(), "alice")
}

func TestLoginExternalProviderVanishedIsNotFound(t *testing.T) {
	dbtest.FreshRateWindow()
	idpID := uuid.New()
	svc, client, _ := newConnectorService(t, func(org uuid.UUID) sdk.AuthConnector { return directory(org, idpID) })
	_, err := loginExternal(client, idpID, "alice", testPassword)
	require.NoError(t, err, "control: the provider answers")

	conn, _ := svc.Connector("ldap")
	conn.(*formConnectorFake).password = func(string, string) (IdPRef, ExternalIdentity, error) {
		return IdPRef{}, ExternalIdentity{}, fmt.Errorf("ldap: idp: %w", sdk.ErrNotFound) // disabled after List
	}
	_, err = loginExternal(client, idpID, "alice", testPassword)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, "not_found: identity provider not found: not found", err.Error())
}

func TestLoginExternalNoAccount(t *testing.T) {
	idpID := uuid.New()
	svc, client, _ := newConnectorService(t, func(org uuid.UUID) sdk.AuthConnector { return directory(org, idpID) })

	_, err := loginExternal(client, idpID, "alice", testPassword)
	require.NoError(t, err, "control: a member signs in")
	before := countRows(t, sysOf(t, svc), "SELECT count(*) FROM user_session")
	res, err := loginExternal(client, idpID, "nobody", testPassword)
	assert.Nil(t, res)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.Equal(t, "permission_denied: no linked account: permission denied", err.Error())
	assert.Equal(t, before, countRows(t, sysOf(t, svc), "SELECT count(*) FROM user_session"), "no session")
	assert.Zero(t, countRows(t, sysOf(t, svc), "SELECT count(*) FROM users WHERE email = 'nobody@example.com'"), "no signup")
}

func TestLoginExternalRedirectIdPNotFound(t *testing.T) {
	samlID, ldapID := uuid.New(), uuid.New()
	var ldap *formConnectorFake
	_, client, _ := newConnectorService(t,
		func(uuid.UUID) sdk.AuthConnector {
			return &formConnectorFake{kind: "saml", idps: []sdk.IdPInfo{{ID: samlID, Name: "Corp"}}}
		},
		func(org uuid.UUID) sdk.AuthConnector { ldap = directory(org, ldapID); return ldap })

	_, err := loginExternal(client, ldapID, "alice", testPassword)
	require.NoError(t, err, "control: the form IdP")
	for _, id := range []uuid.UUID{samlID, uuid.New()} { // a redirect IdP, an unknown id
		_, err := loginExternal(client, id, "alice", testPassword)
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), id)
		assert.Equal(t, "not_found: identity provider not found: not found", err.Error())
	}
	assert.Equal(t, 1, ldap.calls, "Password runs only for the form IdP")
}

// noListFake is a connector whose List must not be called.
type noListFake struct {
	*formConnectorFake
	t *testing.T
}

func (f noListFake) List(context.Context, uuid.UUID) ([]sdk.IdPInfo, error) {
	f.t.Error("List called")
	return nil, nil
}

// TestLoginExternalManyOrgs: the form finds the provider of whatever
// organization and connector has it without listing any, past a connector
// without a license, without password logins and without the id.
func TestLoginExternalManyOrgs(t *testing.T) {
	ldapID := uuid.New()
	svc, client, _ := newConnectorService(t)
	pool := sysOf(t, svc)
	other := seedOrg(t, pool, "Other")
	join(t, pool, other, userID(t, svc, "alice"), "member")
	unlicensed := directory(other, ldapID)
	unlicensed.kind, unlicensed.password = "a_unlicensed", func(string, string) (IdPRef, ExternalIdentity, error) {
		return IdPRef{}, ExternalIdentity{}, fmt.Errorf("feature not licensed: %w", apperr.ErrPermissionDenied)
	}
	elsewhere, ldap := directory(other, uuid.New()), directory(other, ldapID)
	elsewhere.kind = "b_elsewhere"
	for _, f := range []*formConnectorFake{unlicensed, elsewhere, {kind: "c_redirect"}, ldap} {
		require.NoError(t, svc.cfg.Connectors.Add(noListFake{f, t}))
	}

	res, err := loginExternal(client, ldapID, "alice", testPassword)
	require.NoError(t, err)
	c, err := http.ParseSetCookie(res.Header().Get("Set-Cookie"))
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(t.Context(), c.Value)
	require.NoError(t, err)
	assert.Equal(t, other, p.OrgID, "the organization of the provider")
	assert.Equal(t, map[string]any{"idp_id": ldapID.String(), "method": "ldap"}, lastLoginData(t, pool))
	assert.Equal(t, []int{0, 1}, []int{elsewhere.calls, ldap.calls})
	_, err = loginExternal(client, uuid.New(), "alice", testPassword)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "no connector has the id")
}

// TestLoginExternalFailingConnector: a connector that fails does not hide the
// provider of the next one; without another the provider is unavailable.
func TestLoginExternalFailingConnector(t *testing.T) {
	ldapID, brokenID := uuid.New(), uuid.New()
	svc, client, _ := newConnectorService(t, func(org uuid.UUID) sdk.AuthConnector { return directory(org, ldapID) })
	var logs bytes.Buffer
	svc.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	require.NoError(t, svc.cfg.Connectors.Add(&formConnectorFake{kind: "a_broken", idps: []sdk.IdPInfo{{ID: ldapID}, {ID: brokenID}},
		password: func(string, string) (IdPRef, ExternalIdentity, error) {
			return IdPRef{}, ExternalIdentity{}, errors.New("store down")
		}}))

	res, err := loginExternal(client, ldapID, "alice", testPassword)
	require.NoError(t, err)
	assert.NotEmpty(t, res.Header().Get("Set-Cookie"))
	assert.Contains(t, logs.String(), "kind=a_broken")
	_, err = loginExternal(client, ldapID, "alice", "wrong password")
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "the answer of the connector that has it")
	_, err = loginExternal(client, brokenID, "alice", testPassword)
	assert.EqualError(t, err, "unavailable: identity provider unavailable: unavailable")
}

func TestLoginExternalRateLimited(t *testing.T) {
	idpID := uuid.New()
	var ldap *formConnectorFake
	svc, client, _ := newConnectorService(t, func(org uuid.UUID) sdk.AuthConnector { ldap = directory(org, idpID); return ldap })
	dbtest.OneRateWindow(t, svc.pool)

	for i := range LoginPerIPEmail {
		login := "alice"
		if i%2 == 1 {
			login = "ALICE" // one key per lower-cased login
		}
		_, err := loginExternal(client, idpID, login, "wrong password")
		require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), i)
	}
	_, err := loginExternal(client, idpID, "Alice", testPassword)
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	assert.Equal(t, "resource_exhausted: too many requests", err.Error())
	assert.Equal(t, LoginPerIPEmail, ldap.calls, "the limited attempt never reaches the IdP")
	_, err = loginExternal(client, idpID, "bob", testPassword)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "another login keeps its own count")
}

func TestListIdentityProvidersConnectorDown(t *testing.T) {
	ldapID := uuid.New()
	down := func(uuid.UUID) sdk.AuthConnector {
		return &formConnectorFake{kind: "saml", idps: []sdk.IdPInfo{{ID: uuid.New(), Name: "Corp"}}, listErr: errors.New("saml: store down")}
	}
	svc, client, org := newConnectorService(t, down, func(org uuid.UUID) sdk.AuthConnector { return directory(org, ldapID) })
	oidc := seedProvider(t, sysOf(t, svc), org, "Azure", true)
	var logs bytes.Buffer
	svc.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	conn, _ := svc.Connector("saml")

	res, err := client.ListIdentityProviders(context.Background(), connect.NewRequest(&werbotv1.AuthServiceListIdentityProvidersRequest{}))
	require.NoError(t, err, "one failing connector does not fail the list")
	var got []string
	for _, p := range res.Msg.GetProviders() {
		got = append(got, p.GetId()+" "+p.GetKind())
	}
	assert.Equal(t, []string{oidc.String() + " oidc", ldapID.String() + " ldap"}, got)
	assert.Equal(t, 1, strings.Count(logs.String(), "identity provider list failed"))
	assert.Contains(t, logs.String(), "kind=saml org_id="+org.String())

	_, err = loginExternal(client, ldapID, "alice", testPassword)
	require.NoError(t, err, "the other connector still signs in")
	conn.(*formConnectorFake).listErr = nil
	res, err = client.ListIdentityProviders(context.Background(), connect.NewRequest(&werbotv1.AuthServiceListIdentityProvidersRequest{}))
	require.NoError(t, err)
	assert.Len(t, res.Msg.GetProviders(), 3, "control: listed again once List works")
}

// userID is the id of the user login.
func userID(t *testing.T, svc *Service, login string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, sysOf(t, svc).QueryRow(context.Background(), "SELECT id FROM users WHERE login = $1", login).Scan(&id))
	return id
}
