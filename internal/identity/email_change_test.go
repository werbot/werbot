package identity

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const emailChangeURLPrefix = "https://werbot.test/confirm-email/"

// requestEmailChange asks for email as the caller of ctx, keeping the name, and
// returns the token of the link mailed to email.
func requestEmailChange(ctx context.Context, t *testing.T, svc *Service, q *dbtest.Mails, email string) string {
	t.Helper()
	u, err := svc.Profile(ctx)
	require.NoError(t, err)
	_, err = svc.UpdateProfile(ctx, u.Name, email, testPassword)
	require.NoError(t, err)
	return emailChangeToken(t, q, email)
}

// emailChangeToken is the token of the last change link mailed to email.
func emailChangeToken(t *testing.T, q *dbtest.Mails, email string) string {
	t.Helper()
	mails := q.Of("email_change")
	require.NotEmpty(t, mails)
	last := mails[len(mails)-1]
	require.Equal(t, email, last.To)
	return strings.TrimPrefix(last.Data["url"], emailChangeURLPrefix)
}

func emailOf(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) (email string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT email FROM users WHERE id = $1", userID).Scan(&email))
	return email
}

// TestEmailChangeWaitsForLink: a new email sends a link to the new address and
// changes nothing else; the old address keeps signing in until the link is
// followed, without a session; then the new address is set and proved, and
// every session and reset link of the old one ends.
func TestEmailChangeWaitsForLink(t *testing.T) {
	svc, pool, q := newTestService(t)
	acme := seedOrg(t, pool, "Acme")
	alice := seedUser(t, pool, acme, "alice", principal.RoleOwner)
	seedUser(t, pool, acme, "bob", principal.RoleMember)
	resetToken := requestReset(t, svc, q)
	ctx, _ := loginCtx(t, svc, "alice")
	_, other := loginCtx(t, svc, "alice")
	_, bobs := loginCtx(t, svc, "bob")
	bg := context.Background()

	u, err := svc.UpdateProfile(ctx, "Alice New", "  New@Example.com ", testPassword)
	require.NoError(t, err)
	assert.Equal(t, []string{"Alice New", "alice@example.com"}, []string{u.Name, u.Email}, "the name changes at once, the email waits")
	assert.Equal(t, []string{"new@example.com"}, q.To("email_change"), "the link goes to the new address only")
	pending, err := svc.PendingEmail(ctx)
	require.NoError(t, err)
	assert.Equal(t, "new@example.com", pending)
	_, err = svc.AuthenticateSession(bg, other)
	require.NoError(t, err, "other sessions stay until the link")
	_, err = svc.Login(bg, "alice@example.com", testPassword, "test")
	require.NoError(t, err, "the old address signs in until the link")
	assert.False(t, emailVerified(t, pool, alice))
	assert.Equal(t, map[string]any{"email_change_requested": true}, profileAuditData(t, pool))
	assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM one_time_token WHERE kind = 'email_change'
		AND expires_at - created_at = interval '1 hour'`), "the link lives as long as a reset link")

	require.NoError(t, svc.ConfirmEmailChange(bg, emailChangeToken(t, q, "new@example.com")))
	assert.Equal(t, "new@example.com", emailOf(t, pool, alice))
	assert.True(t, emailVerified(t, pool, alice), "the link proves the new address")
	assert.Zero(t, sessionsOf(t, pool, alice), "the link ends every session of the old address")
	_, err = svc.AuthenticateSession(bg, bobs)
	require.NoError(t, err, "bob's session stays")
	assert.ErrorIs(t, svc.ResetPassword(bg, resetToken, "new correct horse"), errInvalidToken, "a reset link sent to the old address is void")
	_, err = svc.Login(bg, "alice@example.com", testPassword, "test")
	require.ErrorIs(t, err, errInvalidCredentials)
	_, err = svc.Login(bg, "new@example.com", testPassword, "test")
	require.NoError(t, err)
	pending, err = svc.PendingEmail(principal.With(bg, principal.Principal{UserID: alice, OrgID: acme}))
	require.NoError(t, err)
	assert.Empty(t, pending, "nothing waits after the link")
	assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM audit_event WHERE action = 'profile.update' AND org_id = $1
		AND data = '{"email_changed": true}'`, acme))
}

// TestEmailChangeNewRequestVoidsOlder: only the newest link changes the email.
func TestEmailChangeNewRequestVoidsOlder(t *testing.T) {
	svc, pool, q := newTestService(t)
	alice := seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	ctx, _ := loginCtx(t, svc, "alice")

	first := requestEmailChange(ctx, t, svc, q, "first@example.com")
	second := requestEmailChange(ctx, t, svc, q, "second@example.com")
	require.ErrorIs(t, svc.ConfirmEmailChange(context.Background(), first), errInvalidToken)
	assert.Equal(t, "alice@example.com", emailOf(t, pool, alice))
	require.NoError(t, svc.ConfirmEmailChange(context.Background(), second), "control: the newest link")
	assert.Equal(t, "second@example.com", emailOf(t, pool, alice))
}

// TestEmailChangeVoidedByNewPassword: a reset or a password change voids a
// waiting link; a link asked for afterwards works.
func TestEmailChangeVoidedByNewPassword(t *testing.T) {
	for name, set := range map[string]func(context.Context, *testing.T, *Service, *dbtest.Mails){
		"reset": func(_ context.Context, t *testing.T, svc *Service, q *dbtest.Mails) {
			require.NoError(t, svc.RequestPasswordReset(t.Context(), "alice@example.com"))
			raw := strings.TrimPrefix(q.Of("password_reset")[0].Data["url"], resetURLPrefix)
			require.NoError(t, svc.ResetPassword(t.Context(), raw, nextPassword))
		},
		"new password": func(ctx context.Context, t *testing.T, svc *Service, _ *dbtest.Mails) {
			require.NoError(t, svc.ChangePassword(ctx, testPassword, nextPassword))
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, pool, q := newTestService(t)
			alice := seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
			ctx, _ := loginCtx(t, svc, "alice")
			raw := requestEmailChange(ctx, t, svc, q, "new@example.com")

			set(ctx, t, svc, q)
			require.ErrorIs(t, svc.ConfirmEmailChange(context.Background(), raw), errInvalidToken)
			assert.Equal(t, "alice@example.com", emailOf(t, pool, alice))

			res, err := svc.Login(t.Context(), "alice@example.com", nextPassword, "test")
			require.NoError(t, err)
			ctx = principal.With(context.Background(), sessionOf(t, svc, res.Token))
			_, err = svc.UpdateProfile(ctx, "alice", "new@example.com", nextPassword)
			require.NoError(t, err)
			require.NoError(t, svc.ConfirmEmailChange(context.Background(), emailChangeToken(t, q, "new@example.com")), "control: a newer link")
			assert.Equal(t, "new@example.com", emailOf(t, pool, alice))
		})
	}
}

// TestEmailChangeAddressTakenMeanwhile: a link whose address another user took,
// or whose domain another organization verified, after it was sent gets one
// answer, changes nothing and stays unspent; once the address is free again it works.
func TestEmailChangeAddressTakenMeanwhile(t *testing.T) {
	for name, tc := range map[string]struct {
		email      string
		take, free string // SQL; $1 bob, $2 the other organization
	}{
		"taken by another user": {email: "new@example.com",
			take: "UPDATE users SET email = 'new@example.com' WHERE id = $1 AND $2::uuid IS NOT NULL",
			free: "UPDATE users SET email = 'bob@example.com' WHERE id = $1 AND $2::uuid IS NOT NULL"},
		"domain verified by another organization": {email: "new@example.org",
			take: "INSERT INTO org_domain (org_id, domain, token, verified_at) SELECT $2, 'example.org', repeat('x', 43), now() WHERE $1::uuid IS NOT NULL",
			free: "UPDATE org_domain SET verified_at = NULL WHERE org_id = $2 AND $1::uuid IS NOT NULL"},
	} {
		t.Run(name, func(t *testing.T) {
			svc, pool, q := newTestService(t)
			acme, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
			alice := seedUser(t, pool, acme, "alice", principal.RoleOwner)
			bob := seedUser(t, pool, other, "bob", principal.RoleOwner)
			ctx, _ := loginCtx(t, svc, "alice")
			raw := requestEmailChange(ctx, t, svc, q, tc.email)

			_, err := pool.Exec(t.Context(), tc.take, bob, other)
			require.NoError(t, err)
			before := accountState(t, pool)
			err = svc.ConfirmEmailChange(context.Background(), raw)
			require.ErrorIs(t, err, apperr.ErrAlreadyExists)
			assert.Equal(t, errEmailInUse.Error(), err.Error(), "one answer for both refusals")
			assert.Equal(t, before, accountState(t, pool), "a refusal writes nothing")
			assert.Equal(t, 1, sessionsOf(t, pool, alice), "the session stays")
			assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM one_time_token WHERE kind = 'email_change' AND used_at IS NULL"), "the link stays unspent")

			_, err = pool.Exec(t.Context(), tc.free, bob, other)
			require.NoError(t, err)
			require.NoError(t, svc.ConfirmEmailChange(context.Background(), raw), "control: the address is free again")
			assert.Equal(t, tc.email, emailOf(t, pool, alice))
		})
	}
}

// TestEmailChangeAddressTakenDuringLink: another user who takes the address
// while the link is followed wins; the link changes nothing and stays unspent.
func TestEmailChangeAddressTakenDuringLink(t *testing.T) {
	svc, pool, q := newTestService(t)
	acme := seedOrg(t, pool, "Acme")
	alice := seedUser(t, pool, acme, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, acme, "bob", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")
	raw := requestEmailChange(ctx, t, svc, q, "new@example.com")

	err := lockedDuring(t, pool, func() error { return svc.ConfirmEmailChange(context.Background(), raw) }, "",
		lock("UPDATE users SET email = 'new@example.com' WHERE id = $1", bob), nothing)
	require.ErrorIs(t, err, apperr.ErrAlreadyExists)
	assert.Equal(t, "alice@example.com", emailOf(t, pool, alice))
	assert.Equal(t, 1, sessionsOf(t, pool, alice), "the session stays")
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM one_time_token WHERE kind = 'email_change' AND used_at IS NULL"), "the link stays unspent")
}

// TestEmailChangeRequestChecks: an address in use or under a domain another
// organization verified is refused when asked for with one answer, and no link
// is sent; the caller's own organization's domain is not, asked for or
// followed.
func TestEmailChangeRequestChecks(t *testing.T) {
	svc, pool, q := newTestService(t)
	acme, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	alice := seedUser(t, pool, acme, "alice", principal.RoleOwner)
	seedUser(t, pool, other, "bob", principal.RoleOwner)
	verifyDomain(t, pool, acme, "acme.example")
	verifyDomain(t, pool, other, "other.example")
	ctx, _ := loginCtx(t, svc, "alice")

	raw := requestEmailChange(ctx, t, svc, q, "alice@acme.example")
	for _, email := range []string{"BOB@example.com", "alice@other.example"} {
		_, err := svc.UpdateProfile(ctx, "alice", email, testPassword)
		require.ErrorIs(t, err, apperr.ErrAlreadyExists, email)
		assert.Equal(t, errEmailInUse.Error(), err.Error(), "one answer for both refusals: %s", email)
	}
	assert.Equal(t, []string{"alice@acme.example"}, q.To("email_change"))
	pending, err := svc.PendingEmail(ctx)
	require.NoError(t, err)
	assert.Equal(t, "alice@acme.example", pending, "a refused request keeps the waiting link")
	require.NoError(t, svc.ConfirmEmailChange(context.Background(), raw), "the own organization's domain at the link")
	assert.Equal(t, "alice@acme.example", emailOf(t, pool, alice))
}

// TestEmailChangeWithoutMailDelivery: without mail delivery a new email is
// refused and nothing is stored, the name of the same call included.
func TestEmailChangeWithoutMailDelivery(t *testing.T) {
	svc, pool, q := newTestService(t)
	svc.cfg.MailDelivery = false
	alice := seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	ctx, _ := loginCtx(t, svc, "alice")

	_, err := svc.UpdateProfile(ctx, "Alice New", "alice@example.com", "")
	require.NoError(t, err, "control: a name change needs no mail")
	_, err = svc.UpdateProfile(ctx, "Alice Newer", "new@example.com", testPassword)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM one_time_token WHERE kind = 'email_change'"))
	assert.Empty(t, q.Of("email_change"))
	assert.Equal(t, []string{"Alice New", "alice@example.com"}, []string{nameOf(t, pool, alice), emailOf(t, pool, alice)})
}

func nameOf(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) (name string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT name FROM users WHERE id = $1", userID).Scan(&name))
	return name
}

// TestEmailChangeLinkSingleUse: a followed link is spent.
func TestEmailChangeLinkSingleUse(t *testing.T) {
	svc, pool, q := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleOwner)
	ctx, _ := loginCtx(t, svc, "alice")
	raw := requestEmailChange(ctx, t, svc, q, "new@example.com")

	require.NoError(t, svc.ConfirmEmailChange(context.Background(), raw))
	require.ErrorIs(t, svc.ConfirmEmailChange(context.Background(), raw), errInvalidToken)
}

// TestEmailChangeLinkActsOnItsUser: the token alone authorizes, as a reset
// link does; whoever follows it, signed in or not, changes only the email of
// the user who asked for it.
func TestEmailChangeLinkActsOnItsUser(t *testing.T) {
	svc, pool, q := newTestService(t)
	acme := seedOrg(t, pool, "Acme")
	alice := seedUser(t, pool, acme, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, acme, "bob", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")
	raw := requestEmailChange(ctx, t, svc, q, "new@example.com")
	bobCtx, _ := loginCtx(t, svc, "bob")

	require.NoError(t, svc.ConfirmEmailChange(bobCtx, raw))
	assert.Equal(t, "new@example.com", emailOf(t, pool, alice))
	assert.Equal(t, "bob@example.com", emailOf(t, pool, bob))
	_, err := svc.CurrentSession(bobCtx)
	require.NoError(t, err, "bob's session stays")
}
