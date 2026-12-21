package identity

import (
	"context"
	"crypto/rand"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// addDomain stores domain as a claim of orgID that is not verified yet.
func addDomain(t *testing.T, pool *pgxpool.Pool, orgID uuid.UUID, domain string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), "INSERT INTO org_domain (org_id, domain, token) VALUES ($1, $2, $3)",
		orgID, domain, (rand.Text() + rand.Text())[:43])
	require.NoError(t, err)
}

// verifyDomain makes orgID the organization that verified domain.
func verifyDomain(t *testing.T, pool *pgxpool.Pool, orgID uuid.UUID, domain string) {
	t.Helper()
	addDomain(t, pool, orgID, domain)
	_, err := pool.Exec(context.Background(), "UPDATE org_domain SET verified_at = now() WHERE org_id = $1 AND domain = $2", orgID, domain)
	require.NoError(t, err)
}

// accountState is every user, membership and audit event.
func accountState(t *testing.T, pool *pgxpool.Pool) (out []string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT array_agg(x ORDER BY x) FROM (SELECT m::text AS x FROM membership m
		UNION ALL SELECT u::text FROM users u UNION ALL SELECT a::text FROM audit_event a) s`).Scan(&out))
	return out
}

func TestEmailDomain(t *testing.T) {
	for email, want := range map[string]string{
		"bob@corp.example.test": "corp.example.test", `"a@b"@corp.example.test`: "corp.example.test",
		"bob@corp.example.test.": "corp.example.test", "bob@bücher.example.test": "xn--bcher-kva.example.test",
		"bob@": "", "bob": "", "": "",
	} {
		assert.Equal(t, want, emailDomain(email), email)
	}
}

// TestProvisionForeignUser: an organization takes over an existing user only
// as a member already, by the verified domain of the email, or when the user
// belongs nowhere and is no instance admin. A refusal writes nothing.
func TestProvisionForeignUser(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	users := map[string]uuid.UUID{}
	for _, login := range []string{"foreign", "both", "free", "loose", "admin"} {
		users[login] = seedUser(t, pool, b, login, principal.RoleAdmin)
		setEmailVerified(t, pool, users[login])
	}
	join(t, pool, a, users["both"], principal.RoleMember)
	setInstanceAdmin(t, pool, users["admin"], true)
	_, err := pool.Exec(t.Context(), "DELETE FROM membership WHERE user_id = ANY($1)", []uuid.UUID{users["free"], users["loose"], users["admin"]})
	require.NoError(t, err)
	refused := func(login, why string) {
		t.Helper()
		before := accountState(t, pool)
		id, created, err := provision(t, svc, pool, a, ProvisionInput{Email: login + "@example.com"})
		require.ErrorIs(t, err, apperr.ErrAlreadyExists, why)
		assert.Equal(t, []any{uuid.Nil, false}, []any{id, created}, why)
		assert.Equal(t, before, accountState(t, pool), why)
	}
	links := func(login, why string) {
		t.Helper()
		id, created, err := provision(t, svc, pool, a, ProvisionInput{Email: login + "@example.com"})
		require.NoError(t, err, why)
		assert.Equal(t, []any{users[login], false}, []any{id, created}, why)
		assert.Equal(t, principal.RoleMember, memberRole(t, pool, a, users[login]), why)
	}

	links("both", "a member of A already")
	links("free", "a user without an organization")
	refused("foreign", "a member of B only")
	refused("admin", "an instance admin without an organization")
	addDomain(t, pool, a, "example.com")
	verifyDomain(t, pool, a, "sub.example.com")
	refused("foreign", "a claimed domain and a verified subdomain prove nothing")
	verifyDomain(t, pool, b, "example.com")
	refused("foreign", "the domain of B")
	refused("loose", "a user without an organization, the domain of B")
	_, err = pool.Exec(t.Context(), "DELETE FROM org_domain")
	require.NoError(t, err)
	verifyDomain(t, pool, a, "example.com")
	links("foreign", "the verified domain of A")
	links("loose", "the verified domain of A")
	links("admin", "the verified domain of A")
	assert.Equal(t, principal.RoleAdmin, memberRole(t, pool, b, users["foreign"]), "the membership in B stays")
}

// TestProvisionDomainOfAnotherOrg: an organization creates no account for an
// address whose domain another one verified, as a sign-up does not; a claim
// alone and its own domain do not stop it.
func TestProvisionDomainOfAnotherOrg(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	addDomain(t, pool, b, "claimed.example.test")
	verifyDomain(t, pool, b, "b.example.test")
	verifyDomain(t, pool, a, "a.example.test")
	for _, domain := range []string{"free.example.test", "claimed.example.test", "a.example.test"} {
		_, created, err := provision(t, svc, pool, a, ProvisionInput{Email: "carol@" + domain})
		require.NoError(t, err, domain)
		assert.True(t, created, domain)
	}
	for _, email := range []string{"dave@b.example.test", "Dave@B.Example.Test."} {
		id, created, err := provision(t, svc, pool, a, ProvisionInput{Email: email})
		require.ErrorIs(t, err, apperr.ErrAlreadyExists, email)
		assert.Equal(t, []any{uuid.Nil, false}, []any{id, created}, email)
	}
	assert.Equal(t, []int{3, 3}, []int{countRows(t, pool, "SELECT count(*) FROM users"), countRows(t, pool, "SELECT count(*) FROM membership")})
	_, created, err := provision(t, svc, pool, b, ProvisionInput{Email: "dave@b.example.test"})
	require.NoError(t, err)
	assert.True(t, created, "control: the owner of the domain")
}

// TestProvisionAtTheSameTime: the user stays as the trust saw it. The second
// of two organizations that take over a user without one waits and is refused;
// an email that moves away meanwhile is a new account, not the user who had it.
func TestProvisionAtTheSameTime(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a, b, c := seedOrg(t, pool, "A"), seedOrg(t, pool, "B"), seedOrg(t, pool, "C")
	free, foreign := seedUser(t, pool, c, "free", principal.RoleMember), seedUser(t, pool, c, "foreign", principal.RoleMember)
	setEmailVerified(t, pool, free)
	_, err := pool.Exec(t.Context(), "DELETE FROM membership WHERE user_id = $1", free)
	require.NoError(t, err)

	err = lockedDuring(t, pool, func() error {
		_, _, err := provision(t, svc, pool, b, ProvisionInput{Email: "free@example.com"})
		return err
	}, "", func(tx pgx.Tx) error {
		_, _, err := svc.Provision(t.Context(), tx, a, ProvisionInput{Email: "free@example.com"})
		return err
	}, nothing)
	require.ErrorIs(t, err, apperr.ErrAlreadyExists)
	assert.Equal(t, principal.RoleMember, memberRole(t, pool, a, free))
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM membership WHERE user_id = $1", free))

	var id uuid.UUID
	var created bool
	require.NoError(t, lockedDuring(t, pool, func() (err error) {
		id, created, err = provision(t, svc, pool, a, ProvisionInput{Email: "foreign@example.com"})
		return err
	}, "", lock("UPDATE users SET email = 'moved@example.com' WHERE id = $1", foreign), nothing))
	assert.True(t, created)
	assert.NotEqual(t, foreign, id)
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM membership WHERE user_id = $1", foreign), "only C")
}

// TestProvisionInOrgTx: the trust in a foreign user needs werbot_system; in a
// transaction of the organization, which sees neither the user nor the other
// memberships, Provision links nobody.
func TestProvisionInOrgTx(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	setEmailVerified(t, pool, seedUser(t, pool, b, "bob", principal.RoleMember))
	in := ProvisionInput{Email: "bob@example.com"}
	err := dbx.InOrg(t.Context(), svc.pool, a, uuid.Nil, func(tx pgx.Tx) error {
		_, _, err := svc.Provision(t.Context(), tx, a, in)
		return err
	})
	require.Error(t, err)
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1", a))
	verifyDomain(t, pool, a, "example.com")
	_, _, err = provision(t, svc, pool, a, in)
	require.NoError(t, err, "control: as werbot_system, with the domain")
}

// TestExternalLoginEmailVerifiedTrust: an identity provider verifies the
// user's email only for the only organization or by the verified domain of its
// own; without the trust the login works.
func TestExternalLoginEmailVerifiedTrust(t *testing.T) {
	for name, tc := range map[string]struct {
		second, member bool   // a second organization exists; bob is its member
		domain         string // which organization verified example.com
		want           bool
	}{
		"only organization":                       {want: true},
		"only organization, verified domain":      {domain: "here", want: true},
		"two, no other membership":                {second: true},
		"two, no other membership, domain here":   {second: true, domain: "here", want: true},
		"two, no other membership, elsewhere":     {second: true, domain: "elsewhere"},
		"two, other membership":                   {second: true, member: true},
		"two, other membership, domain here":      {second: true, member: true, domain: "here", want: true},
		"two, other membership, domain elsewhere": {second: true, member: true, domain: "elsewhere"},
		"two, other membership, domain claimed":   {second: true, member: true, domain: "claimed"},
	} {
		t.Run(name, func(t *testing.T) {
			svc, pool, _ := newTestService(t)
			org := seedOrg(t, pool, "acme")
			bob := seedUser(t, pool, org, "bob", principal.RoleMember)
			var other uuid.UUID
			if tc.second {
				other = seedOrg(t, pool, "other")
			}
			if tc.member {
				join(t, pool, other, bob, principal.RoleMember)
			}
			switch tc.domain {
			case "here":
				verifyDomain(t, pool, org, "example.com")
			case "elsewhere":
				verifyDomain(t, pool, other, "example.com")
			case "claimed":
				addDomain(t, pool, org, "example.com")
			}
			ref := linkRef(pool, org, seedProvider(t, pool, org, "corp", true))
			token, err := extLogin(t, svc, ref, externalIn("sub-bob", "bob@example.com"))
			require.NoError(t, err)
			assert.NotEmpty(t, token, "the login works either way")
			assert.Equal(t, tc.want, emailVerified(t, pool, bob))
		})
	}
}

// TestSignupDomainOfAnotherOrg: a login signs nobody up whose email domain
// another organization verified; a claim alone does not block it.
func TestSignupDomainOfAnotherOrg(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	ref := signupRef(pool, a, seedProvider(t, pool, a, "corp", true))
	addDomain(t, pool, b, "claimed.example.test")
	verifyDomain(t, pool, b, "b.example.test")
	verifyDomain(t, pool, a, "a.example.test")

	for _, domain := range []string{"free.example.test", "claimed.example.test", "a.example.test", "sub.b.example.test"} {
		_, err := extLogin(t, svc, ref, externalIn("sub-"+domain, "carol@"+domain))
		require.NoError(t, err, domain)
	}
	users, links := countRows(t, pool, "SELECT count(*) FROM users"), countRows(t, pool, "SELECT count(*) FROM user_idp_link")
	require.Equal(t, []int{4, 4}, []int{users, links}, "control: the others signed up")
	for _, email := range []string{"dave@b.example.test", "Dave@B.Example.Test", "dave@b.example.test."} {
		_, err := extLogin(t, svc, ref, externalIn("sub-dave", email))
		require.ErrorIs(t, err, ErrNoAccount, email)
	}
	assert.Equal(t, users, countRows(t, pool, "SELECT count(*) FROM users"), "no account")
	assert.Equal(t, links, countRows(t, pool, "SELECT count(*) FROM user_idp_link"), "no link")
	assert.Equal(t, 4, loginAudits(t, pool), "no login")

	seedUser(t, pool, a, "erin", principal.RoleMember)
	verifyDomain(t, pool, b, "example.com")
	_, err := extLogin(t, svc, ref, externalIn("sub-erin", "erin@example.com"))
	assert.NoError(t, err, "a member of A still signs in")
}
