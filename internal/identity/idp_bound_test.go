package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// one is the single value query returns.
func one[T any](t *testing.T, pool *pgxpool.Pool, query string, args ...any) (v T) {
	t.Helper()
	require.NoError(t, pool.QueryRow(t.Context(), query, args...).Scan(&v))
	return v
}

// boundSession signs the user with email in through an identity provider of
// org and returns the session token: bound while there is another
// organization and org has not verified the domain of the user's email.
func boundSession(t *testing.T, svc *Service, pool *pgxpool.Pool, org uuid.UUID, email string) string {
	t.Helper()
	ref := linkRef(pool, org, seedProvider(t, pool, org, "idp-"+uuid.NewString(), true))
	token, err := extLogin(t, svc, ref, externalIn("sub-"+email, email))
	require.NoError(t, err)
	return token
}

// sessionOf is the principal of a session token.
func sessionOf(t *testing.T, svc *Service, token string) principal.Principal {
	t.Helper()
	require.NotEmpty(t, token)
	p, err := svc.AuthenticateSession(t.Context(), token)
	require.NoError(t, err)
	return p
}

// domainStates are what org_domain can say about example.com, the domain of
// every seeded user; here and other are the organizations that claim it.
var domainStates = map[string]func(t *testing.T, pool *pgxpool.Pool, here, other uuid.UUID){
	"no domain": func(*testing.T, *pgxpool.Pool, uuid.UUID, uuid.UUID) {},
	"claimed": func(t *testing.T, pool *pgxpool.Pool, here, _ uuid.UUID) {
		t.Helper()
		addDomain(t, pool, here, "example.com")
	},
	"another domain verified": func(t *testing.T, pool *pgxpool.Pool, here, _ uuid.UUID) {
		t.Helper()
		verifyDomain(t, pool, here, "sub.example.com")
	},
	"verified by another organization": func(t *testing.T, pool *pgxpool.Pool, here, other uuid.UUID) {
		t.Helper()
		addDomain(t, pool, here, "example.com")
		if other != uuid.Nil {
			verifyDomain(t, pool, other, "example.com")
		}
	},
	"verified here": func(t *testing.T, pool *pgxpool.Pool, here, _ uuid.UUID) {
		t.Helper()
		verifyDomain(t, pool, here, "example.com")
	},
}

// TestSessionIdPBound: a session is bound to its organization only when the
// organization's identity provider opened it, with or without a Werbot second
// factor, another organization exists, and the organization has not verified
// the domain of the user's email.
func TestSessionIdPBound(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "alice", principal.RoleMember)
	carol := seedUser(t, pool, org, "carol", principal.RoleMember)
	secret := dbtest.Fixture{}.TOTP(t, pool, svc.cfg.Box, carol)
	redirect := linkRef(pool, org, seedProvider(t, pool, org, "corp", true))
	form := linkRef(pool, org, seedProvider(t, pool, org, "directory", true))
	form.Kind, form.Password = "ldap", true

	external := func(ref IdPRef, login string) (LoginResult, error) {
		return svc.ExternalLogin(t.Context(), ref, externalIn("sub-"+login, login+"@example.com"), "test")
	}
	password := func(login string) (LoginResult, error) {
		return svc.Login(t.Context(), login+"@example.com", testPassword, "test")
	}
	ways := map[string]struct {
		idp, factor bool
		open        func() (LoginResult, error)
	}{
		"password":                   {open: func() (LoginResult, error) { return password("alice") }},
		"password and TOTP":          {factor: true, open: func() (LoginResult, error) { return password("carol") }},
		"redirect":                   {idp: true, open: func() (LoginResult, error) { return external(redirect, "alice") }},
		"redirect, a user with TOTP": {idp: true, open: func() (LoginResult, error) { return external(redirect, "carol") }},
		"form":                       {idp: true, open: func() (LoginResult, error) { return external(form, "alice") }},
		"form and TOTP":              {idp: true, factor: true, open: func() (LoginResult, error) { return external(form, "carol") }},
	}
	var other uuid.UUID
	check := func(t *testing.T, state string) {
		t.Helper()
		for name, way := range ways {
			// The steps and attempts of the sign-ins before this one.
			_, err := pool.Exec(t.Context(), "WITH r AS (DELETE FROM rate_limit) UPDATE totp_secret SET last_step = 0")
			require.NoError(t, err)
			res, err := way.open()
			require.NoError(t, err, name)
			token := res.Token
			if way.factor {
				require.Empty(t, token, name)
				token, err = completeTOTP(t, svc, res, secret)
				require.NoError(t, err, name)
			}
			want := way.idp && other != uuid.Nil && state != "verified here"
			p := sessionOf(t, svc, token)
			assert.Equal(t, want, p.IdPBound, name)
			assert.Equal(t, want, one[bool](t, pool, "SELECT idp_bound FROM user_session WHERE id = $1", p.SessionID), name)
		}
	}
	for _, orgs := range []string{"one organization", "two organizations"} {
		if orgs == "two organizations" {
			other = seedOrg(t, pool, "Other")
		}
		for state, set := range domainStates {
			t.Run(orgs+"/"+state, func(t *testing.T) {
				_, err := pool.Exec(t.Context(), "DELETE FROM org_domain")
				require.NoError(t, err)
				set(t, pool, org, other)
				check(t, state)
			})
		}
	}
}

// TestSessionIdPBoundEmail: the domain is the one of the user's own email in
// its punycode form, whatever email the identity provider names; an
// invitation accepted with a password opens a session that is not bound.
func TestSessionIdPBoundEmail(t *testing.T) {
	svc, pool, q := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedOrg(t, pool, "Other")
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	dora := seedUser(t, pool, org, "dora", principal.RoleMember)
	ref := linkRef(pool, org, seedProvider(t, pool, org, "corp", true))
	bound := func(subject, email string) bool {
		t.Helper()
		token, err := extLogin(t, svc, ref, externalIn(subject, email))
		require.NoError(t, err)
		return sessionOf(t, svc, token).IdPBound
	}

	verifyDomain(t, pool, org, "corp.example.test")
	require.True(t, bound("sub-dora", "dora@example.com"), "linked by the email")
	assert.True(t, bound("sub-dora", "dora@corp.example.test"), "found by the subject: the provider names a verified domain")
	verifyDomain(t, pool, org, "xn--bcher-kva.example.test")
	_, err := pool.Exec(t.Context(), "UPDATE users SET email = 'dora@bücher.example.test' WHERE id = $1", dora)
	require.NoError(t, err)
	assert.False(t, bound("sub-dora", "dora@example.com"))

	ctx, _ := loginCtx(t, svc, "alice")
	token, err := acceptNew(svc, invite(ctx, t, svc, q, "eve@example.com", principal.RoleMember), "eve")
	require.NoError(t, err)
	assert.False(t, sessionOf(t, svc, token).IdPBound)
}

// TestBoundSessionNotInstanceAdmin: an instance admin signed in through an
// identity provider that does not speak for the email has no instance admin
// rights, by cookie, in GetSession and by a CLI token the session approved;
// with the domain verified, as with the password, the rights are there.
func TestBoundSessionNotInstanceAdmin(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	seedOrg(t, s.pool, "Other")
	setInstanceAdmin(t, s.pool, seedUser(t, s.pool, org, "alice", principal.RoleOwner), true)
	check := func(token string, admin bool, why string) {
		t.Helper()
		p := sessionOf(t, s.svc, token)
		cli, ok := whoami(t, s.srv, bearerHeader(s.cliLoginAs(t, p).AccessToken))
		require.True(t, ok)
		for how, got := range map[string]principal.Principal{"cookie": p, "bearer": cli} {
			assert.Equal(t, [2]bool{admin, !admin}, [2]bool{got.InstanceAdmin, got.IdPBound}, "%s, %s", why, how)
			err := principal.RequireInstanceAdmin(principal.With(t.Context(), got))
			if admin {
				require.NoError(t, err, "%s, %s", why, how)
			} else {
				require.ErrorIs(t, err, apperr.ErrPermissionDenied, "%s, %s", why, how)
			}
		}
		res, err := s.auth().GetSession(t.Context(), withCookie(&werbotv1.GetSessionRequest{}, sessionCookieName(true), token))
		require.NoError(t, err)
		assert.Equal(t, admin, res.Msg.GetInstanceAdmin(), why)
	}

	_, password := loginCtx(t, s.svc, "alice")
	check(password, true, "password")
	bound := boundSession(t, s.svc, s.pool, org, "alice@example.com")
	check(bound, false, "identity provider")
	verifyDomain(t, s.pool, org, "example.com")
	check(boundSession(t, s.svc, s.pool, org, "alice@example.com"), true, "identity provider, the domain verified")
	check(bound, false, "a session keeps what it was opened with")
}
