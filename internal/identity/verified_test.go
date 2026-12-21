package identity

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// emailVerified reports whether userID has a verified email.
func emailVerified(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) bool {
	t.Helper()
	return countRows(t, pool, "SELECT count(*) FROM users WHERE id = $1 AND email_verified_at IS NOT NULL", userID) == 1
}

// setEmailVerified sets the verification of userID as a proof of the mailbox would.
func setEmailVerified(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(context.Background(), "UPDATE users SET email_verified_at = now() WHERE id = $1", userID)
	require.NoError(t, err)
}

func userIDByLogin(t *testing.T, pool *pgxpool.Pool, login string) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT id FROM users WHERE login = $1", login).Scan(&id))
	return id
}

// TestAcceptInviteVerifiesEmail: accepting an invite proves the invited
// mailbox in all three ways to accept (new user, existing user by password,
// signed-in user); a refused accept marks nothing.
func TestAcceptInviteVerifiesEmail(t *testing.T) {
	svc, pool, q := newTestService(t)
	org1, org2 := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	alice := seedUser(t, pool, org1, "alice", principal.RoleOwner)
	dave := seedUser(t, pool, org2, "dave", principal.RoleOwner)
	carol := seedUser(t, pool, org2, "carol", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")
	bg := context.Background()

	raw := invite(ctx, t, svc, q, "Bob@Example.com", principal.RoleMember)
	_, err := svc.AcceptInvite(bg, AcceptInput{Token: raw, Login: "bob", Name: "Bob", Password: testPassword}, "test")
	require.NoError(t, err)
	assert.True(t, emailVerified(t, pool, userIDByLogin(t, pool, "bob")), "new user")

	raw = invite(ctx, t, svc, q, "dave@example.com", principal.RoleMember)
	_, err = svc.AcceptInvite(bg, AcceptInput{Token: raw, Password: "wrong password!"}, "test")
	require.ErrorIs(t, err, apperr.ErrUnauthenticated)
	assert.False(t, emailVerified(t, pool, dave), "a refused accept marks nothing")
	_, err = svc.AcceptInvite(bg, AcceptInput{Token: raw, Password: testPassword}, "test")
	require.NoError(t, err)
	assert.True(t, emailVerified(t, pool, dave), "existing user by password")

	raw = invite(ctx, t, svc, q, "carol@example.com", principal.RoleMember)
	carolCtx, _ := loginCtx(t, svc, "carol")
	_, err = svc.AcceptInvite(carolCtx, AcceptInput{Token: raw}, "test")
	require.NoError(t, err)
	assert.True(t, emailVerified(t, pool, carol), "signed-in user")
	assert.False(t, emailVerified(t, pool, alice), "the inviter stays unverified")
}

// TestResetPasswordVerifiesEmail: a reset proves the mailbox it was sent to,
// so it marks the email only while users.email is still that address; a
// reset token without an email marks nothing.
func TestResetPasswordVerifiesEmail(t *testing.T) {
	t.Run("unchanged email", func(t *testing.T) {
		svc, pool, q := newTestService(t)
		alice := seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
		require.NoError(t, svc.ResetPassword(context.Background(), requestReset(t, svc, q), "new correct horse"))
		assert.True(t, emailVerified(t, pool, alice))
	})
	t.Run("email changed after the request", func(t *testing.T) {
		svc, pool, q := newTestService(t)
		alice := seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
		token := requestReset(t, svc, q)
		_, err := pool.Exec(context.Background(), "UPDATE users SET email = 'alice2@example.com' WHERE id = $1", alice)
		require.NoError(t, err)
		require.NoError(t, svc.ResetPassword(context.Background(), token, "new correct horse"), "the password is still reset")
		assert.False(t, emailVerified(t, pool, alice))
	})
	t.Run("token without an email", func(t *testing.T) {
		svc, pool, _ := newTestService(t)
		org := seedOrg(t, pool, "Acme")
		alice := seedUser(t, pool, org, "alice", principal.RoleOwner)
		var raw string
		require.NoError(t, inOrg(t, pool, org, alice, func(st *dbq.Queries) (err error) {
			raw, err = issueToken(context.Background(), st, tokenPasswordReset, tokenClaims{UserID: &alice})
			return err
		}))
		require.NoError(t, svc.ResetPassword(context.Background(), raw, "new correct horse"))
		assert.False(t, emailVerified(t, pool, alice))
	})
}

// TestExternalLoginVerifiesEmail: a login whose IdP vouches for the user's
// own email marks it; an unverified IdP email or another address does not.
func TestExternalLoginVerifiesEmail(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	carol := seedUser(t, pool, org, "carol", principal.RoleMember)
	dave := seedUser(t, pool, org, "dave", principal.RoleMember)
	idp := seedProvider(t, pool, org, "corp", true)
	ref := signupRef(pool, org, idp)
	for user, sub := range map[uuid.UUID]string{carol: "sub-carol", dave: "sub-dave"} {
		_, err := pool.Exec(context.Background(), "INSERT INTO user_idp_link (user_id, idp_id, org_id, subject) VALUES ($1, $2, $3, $4)",
			user, idp, org, sub)
		require.NoError(t, err)
	}

	_, err := extLogin(t, svc, ref, externalIn("sub-bob", "Bob@Example.com"))
	require.NoError(t, err)
	assert.True(t, emailVerified(t, pool, bob), "verified IdP email of the user")

	unverified := externalIn("sub-carol", "carol@example.com")
	unverified.EmailVerified = false
	_, err = extLogin(t, svc, ref, unverified)
	require.NoError(t, err, "a linked subject signs in")
	assert.False(t, emailVerified(t, pool, carol), "unverified IdP email")

	_, err = extLogin(t, svc, ref, externalIn("sub-dave", "dave.other@example.com"))
	require.NoError(t, err, "a linked subject signs in")
	assert.False(t, emailVerified(t, pool, dave), "verified IdP email that is not the user's")

	_, err = extLogin(t, svc, ref, externalIn("sub-erin", "erin@example.com"))
	require.NoError(t, err)
	assert.True(t, emailVerified(t, pool, userIDByLogin(t, pool, "erin")), "signup with a verified email")
}

// TestEmailChangeKeepsVerified: a name change, the same email in another case
// and a request for a new email keep the verification of the current one; the
// link sets the new email proved (TestEmailChangeWaitsForLink).
func TestEmailChangeKeepsVerified(t *testing.T) {
	svc, pool, q := newTestService(t)
	alice := seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	setEmailVerified(t, pool, alice)
	ctx, _ := loginCtx(t, svc, "alice")

	_, err := svc.UpdateProfile(ctx, "Alice New", "alice@example.com", "")
	require.NoError(t, err)
	assert.True(t, emailVerified(t, pool, alice), "name only")
	_, err = svc.UpdateProfile(ctx, "Alice", " ALICE@example.com ", "")
	require.NoError(t, err)
	assert.True(t, emailVerified(t, pool, alice), "the same email in another case")
	requestEmailChange(ctx, t, svc, q, "alice.new@example.com")
	assert.True(t, emailVerified(t, pool, alice), "a request for a new email")
}

// TestSetupOwnerUnverified: neither Setup nor SCIM provisioning proves a
// mailbox.
func TestSetupOwnerUnverified(t *testing.T) {
	svc, pool, _ := newTestService(t)
	_, err := svc.Setup(context.Background(), setupInput("owner@example.com", "owner"), "test")
	require.NoError(t, err)
	assert.False(t, emailVerified(t, pool, userIDByLogin(t, pool, "owner")))

	var org uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT id FROM organization").Scan(&org))
	id, created, err := provision(t, svc, pool, org, ProvisionInput{Email: "scim@example.com"})
	require.NoError(t, err)
	require.True(t, created)
	assert.False(t, emailVerified(t, pool, id))
}

// TestUserByVerifiedEmail: only a verified, enabled member of the
// organization matches, by the email in any case.
func TestUserByVerifiedEmail(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org1, org2 := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	bob := seedUser(t, pool, org1, "bob", principal.RoleMember)
	seedUser(t, pool, org1, "carol", principal.RoleMember)
	dave := seedUser(t, pool, org1, "dave", principal.RoleMember)
	erin := seedUser(t, pool, org2, "erin", principal.RoleMember)
	for _, id := range []uuid.UUID{bob, dave, erin} {
		setEmailVerified(t, pool, id)
	}
	lookup := func(orgID uuid.UUID, email string) (id uuid.UUID, ok bool) {
		t.Helper()
		require.NoError(t, dbx.InOrg(context.Background(), pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
			id, ok, err = svc.UserByVerifiedEmail(context.Background(), tx, orgID, email)
			return err
		}))
		return id, ok
	}
	match := func(orgID uuid.UUID, email string, want uuid.UUID) {
		t.Helper()
		id, ok := lookup(orgID, email)
		assert.True(t, ok, email)
		assert.Equal(t, want, id, email)
	}
	miss := func(orgID uuid.UUID, email, why string) {
		t.Helper()
		id, ok := lookup(orgID, email)
		assert.False(t, ok, why)
		assert.Equal(t, uuid.Nil, id, why)
	}

	match(org1, "bob@example.com", bob)
	match(org1, " Bob@Example.COM ", bob)
	match(org1, "dave@example.com", dave)
	match(org2, "erin@example.com", erin)
	miss(org1, "carol@example.com", "not verified")
	miss(org1, "erin@example.com", "member of another organization")
	miss(org1, "nobody@example.com", "no such user")
	miss(org1, "", "empty email")
	disable(t, pool, org1, dave)
	miss(org1, "dave@example.com", "disabled member")
}

// TestResetPasswordAuditOrg: the reset audit goes to the user's organization,
// or to none for a user without one, and the reset still succeeds.
func TestResetPasswordAuditOrg(t *testing.T) {
	auditOrg := func(t *testing.T, pool *pgxpool.Pool) (org *uuid.UUID) {
		t.Helper()
		require.NoError(t, pool.QueryRow(context.Background(),
			"SELECT org_id FROM audit_event WHERE action = 'auth.password_reset'").Scan(&org))
		return org
	}
	t.Run("member", func(t *testing.T) {
		svc, pool, q := newTestService(t)
		org := seedOrg(t, pool, "Acme")
		seedUser(t, pool, org, "alice", principal.RoleOwner)
		require.NoError(t, svc.ResetPassword(context.Background(), requestReset(t, svc, q), "new correct horse"))
		assert.Equal(t, &org, auditOrg(t, pool))
	})
	t.Run("no organization", func(t *testing.T) {
		svc, pool, q := newTestService(t)
		alice := seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
		token := requestReset(t, svc, q)
		_, err := pool.Exec(context.Background(), "DELETE FROM membership WHERE user_id = $1", alice)
		require.NoError(t, err)
		require.NoError(t, svc.ResetPassword(context.Background(), token, "new correct horse"))
		assert.Nil(t, auditOrg(t, pool))
	})
}
