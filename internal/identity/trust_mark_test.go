package identity

import (
	"context"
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

// verifiedMember is UserByVerifiedEmail of orgID in a transaction of orgID, as
// a module (on-call matching) asks it.
func verifiedMember(t *testing.T, svc *Service, pool *pgxpool.Pool, orgID uuid.UUID, email string) (id uuid.UUID, ok bool) {
	t.Helper()
	require.NoError(t, dbx.InOrg(t.Context(), pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		id, ok, err = svc.UserByVerifiedEmail(t.Context(), tx, orgID, email)
		return err
	}))
	return id, ok
}

// TestProviderMarkInsideB pins what B's own provider changes for bob, a member
// of B with a password, when another organization exists and B verified no
// domain: the sign-ins, the link and B's SCIM work; the address stays unproved,
// so a lookup of B's verified members does not find him by it, and B's SCIM
// does not add back carol, a former member whose address only B's provider
// vouched for, until she proves it.
func TestProviderMarkInsideB(t *testing.T) {
	svc, pool, mails := newTestService(t)
	seedOrg(t, pool, "A")
	b := seedOrg(t, pool, "B")
	bob := seedUser(t, pool, b, "bob", principal.RoleMember)
	ref := linkRef(pool, b, seedProvider(t, pool, b, "corp", true))

	token, err := extLogin(t, svc, ref, externalIn("sub-bob", "bob@example.com"))
	require.NoError(t, err)
	assert.NotEmpty(t, token, "the first sign-in by the email")
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM user_idp_link WHERE user_id = $1 AND org_id = $2", bob, b), "linked")
	token, err = extLogin(t, svc, ref, externalIn("sub-bob", "other@example.com"))
	require.NoError(t, err)
	assert.NotEmpty(t, token, "a sign-in by the linked subject")
	_, err = svc.Login(t.Context(), "bob@example.com", testPassword, "test")
	require.NoError(t, err, "the password sign-in")
	id, created, err := provision(t, svc, pool, b, ProvisionInput{Email: "bob@example.com"})
	require.NoError(t, err)
	assert.Equal(t, []any{bob, false}, []any{id, created}, "B's SCIM links its member")

	assert.False(t, emailVerified(t, pool, bob), "no domain of B: the address stays unproved")
	_, ok := verifiedMember(t, svc, pool, b, "bob@example.com")
	assert.False(t, ok, "not a verified member of B")

	carol := seedUser(t, pool, b, "carol", principal.RoleMember)
	_, err = extLogin(t, svc, ref, externalIn("sub-carol", "carol@example.com"))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), "DELETE FROM membership WHERE user_id = $1", carol)
	require.NoError(t, err)
	before := accountState(t, pool)
	id, created, err = provision(t, svc, pool, b, ProvisionInput{Email: "carol@example.com"})
	require.ErrorIs(t, err, apperr.ErrAlreadyExists, "a former member of B with an unproved address")
	assert.Equal(t, []any{uuid.Nil, false}, []any{id, created})
	assert.Equal(t, before, accountState(t, pool), "a refusal writes nothing")
	require.NoError(t, svc.RequestPasswordReset(t.Context(), "carol@example.com"))
	raw := mails.Of("password_reset")[0].Data["url"][len(resetURLPrefix):]
	require.NoError(t, svc.ResetPassword(t.Context(), raw, nextPassword))
	id, created, err = provision(t, svc, pool, b, ProvisionInput{Email: "carol@example.com"})
	require.NoError(t, err, "control: proved by a reset")
	assert.Equal(t, []any{carol, false}, []any{id, created})

	dave := seedUser(t, pool, b, "dave", principal.RoleMember)
	_, err = pool.Exec(t.Context(), "UPDATE users SET email = 'dave@b.example.test' WHERE id = $1", dave)
	require.NoError(t, err)
	verifyDomain(t, pool, b, "b.example.test")
	_, err = extLogin(t, svc, ref, externalIn("sub-dave", "dave@b.example.test"))
	require.NoError(t, err)
	assert.True(t, emailVerified(t, pool, dave), "control: the verified domain of B")
	id, ok = verifiedMember(t, svc, pool, b, "dave@b.example.test")
	assert.Equal(t, []any{dave, true}, []any{id, ok}, "control: a verified member of B")
}

// TestProvisionMarkOfAnotherOrganization: what B's provider said about an
// address under a domain nobody verified does not let A, which verifies the
// domain later, link B's member with a password. A refusal writes nothing; a
// reset by the holder of the mailbox proves it.
func TestProvisionMarkOfAnotherOrganization(t *testing.T) {
	svc, pool, mails := newTestService(t)
	a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
	bob := seedUser(t, pool, b, "bob", principal.RoleMember)
	ref := linkRef(pool, b, seedProvider(t, pool, b, "corp", true))
	_, err := extLogin(t, svc, ref, externalIn("sub-bob", "bob@example.com"))
	require.NoError(t, err)
	verifyDomain(t, pool, a, "example.com")

	before := accountState(t, pool)
	id, created, err := provision(t, svc, pool, a, ProvisionInput{Email: "bob@example.com"})
	require.ErrorIs(t, err, apperr.ErrAlreadyExists)
	assert.Equal(t, []any{uuid.Nil, false}, []any{id, created})
	assert.Equal(t, before, accountState(t, pool), "a refusal writes nothing")

	require.NoError(t, svc.RequestPasswordReset(t.Context(), "bob@example.com"))
	raw := mails.Of("password_reset")[0].Data["url"][len(resetURLPrefix):]
	require.NoError(t, svc.ResetPassword(t.Context(), raw, nextPassword))
	id, created, err = provision(t, svc, pool, a, ProvisionInput{Email: "bob@example.com"})
	require.NoError(t, err, "control: proved by a reset")
	assert.Equal(t, []any{bob, false}, []any{id, created})
}

// TestProviderSignupMark: a provider signs a new member up either way; it
// proves the address only by its verified domain or as the only organization.
func TestProviderSignupMark(t *testing.T) {
	for name, tc := range map[string]struct {
		second, domain bool // another organization exists; acme verified example.com
		want           bool
	}{
		"only organization":    {want: true},
		"two":                  {second: true},
		"two, verified domain": {second: true, domain: true, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			svc, pool, _ := newTestService(t)
			org := seedOrg(t, pool, "acme")
			if tc.second {
				seedOrg(t, pool, "other")
			}
			if tc.domain {
				verifyDomain(t, pool, org, "example.com")
			}
			_, err := extLogin(t, svc, signupRef(pool, org, seedProvider(t, pool, org, "corp", true)), externalIn("sub-erin", "erin@example.com"))
			require.NoError(t, err)
			assert.Equal(t, principal.RoleMember, memberRole(t, pool, org, userIDByLogin(t, pool, "erin")), "signed up")
			assert.Equal(t, tc.want, emailVerified(t, pool, userIDByLogin(t, pool, "erin")))
		})
	}
}

// TestProviderKeepsMark: a mark set before stays; a login without the trust
// clears nothing.
func TestProviderKeepsMark(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedOrg(t, pool, "A")
	b := seedOrg(t, pool, "B")
	bob := seedUser(t, pool, b, "bob", principal.RoleMember)
	setEmailVerified(t, pool, bob)
	_, err := extLogin(t, svc, linkRef(pool, b, seedProvider(t, pool, b, "corp", true)), externalIn("sub-bob", "bob@example.com"))
	require.NoError(t, err)
	assert.True(t, emailVerified(t, pool, bob))
}

// TestProviderMarkAfterSecondOrganization: the login counts the organizations
// after it locked the user, so a second organization created while it waits
// keeps the address unproved. Control: before, the only organization marks.
func TestProviderMarkAfterSecondOrganization(t *testing.T) {
	svc, pool, _ := newTestService(t)
	a := seedOrg(t, pool, "A")
	bob, carol := seedUser(t, pool, a, "bob", principal.RoleMember), seedUser(t, pool, a, "carol", principal.RoleMember)
	ref := linkRef(pool, a, seedProvider(t, pool, a, "corp", true))
	_, err := extLogin(t, svc, ref, externalIn("sub-carol", "carol@example.com"))
	require.NoError(t, err)
	require.True(t, emailVerified(t, pool, carol), "control: the only organization")
	_, err = pool.Exec(t.Context(), "INSERT INTO user_idp_link (user_id, idp_id, org_id, subject) VALUES ($1, $2, $3, 'sub-bob')", bob, ref.IdPID, a)
	require.NoError(t, err) // the login finds bob by the subject, so the user lock is its first one

	require.NoError(t, lockedDuring(t, pool, func() error {
		_, err := svc.ExternalLogin(context.Background(), ref, externalIn("sub-bob", "bob@example.com"), "test")
		return err
	}, "", lock("SELECT 1 FROM users WHERE id = $1 FOR UPDATE", bob), lock("INSERT INTO organization (name) VALUES ('B')")))
	assert.False(t, emailVerified(t, pool, bob))
}

// TestOtherProofsWithTwoOrganizations: with two organizations and no verified
// domain a reset still proves the mailbox and SCIM still proves none, as with
// one (invitations: TestAcceptInviteVerifiesEmail).
func TestOtherProofsWithTwoOrganizations(t *testing.T) {
	svc, pool, mails := newTestService(t)
	seedOrg(t, pool, "A")
	b := seedOrg(t, pool, "B")
	bob := seedUser(t, pool, b, "bob", principal.RoleMember)
	require.NoError(t, svc.RequestPasswordReset(t.Context(), "bob@example.com"))
	raw := mails.Of("password_reset")[0].Data["url"][len(resetURLPrefix):]
	require.NoError(t, svc.ResetPassword(t.Context(), raw, nextPassword))
	assert.True(t, emailVerified(t, pool, bob), "a reset")
	id, created, err := provision(t, svc, pool, b, ProvisionInput{Email: "scim@example.com"})
	require.NoError(t, err)
	require.True(t, created)
	assert.False(t, emailVerified(t, pool, id), "SCIM")
}
