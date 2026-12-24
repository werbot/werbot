package identity

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// resetToken is a link to set a new password for staff.
func (s supportStand) resetToken(t *testing.T) (raw string) {
	t.Helper()
	require.NoError(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		raw, err = issueToken(t.Context(), newStore(tx), tokenPasswordReset, tokenClaims{UserID: &s.staff, Email: emailOf(t, s.pool, s.staff)})
		return err
	}))
	return raw
}

// TestSupportSignOuts: a password reset by the emailed link ends the access of staff to
// the customer and nobody else's. What a person who is signed in does ends nothing: a
// sign-out, a new password with the old one and a new email.
func TestSupportSignOuts(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	kim, ofKim := dbtest.NewSupport(t, s.pool, dbtest.Tenant{ID: s.customer, Name: "Customer"})
	join(t, s.pool, s.home, kim, principal.RoleMember)
	dbtest.GrantSupport(t, s.pool, ofKim)
	access := func(request uuid.UUID) string { return dbtest.SupportState(t, s.pool, request) }
	caller := func() context.Context {
		return principal.With(t.Context(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.staff, s.home)))
	}
	require.NoError(t, s.svc.Logout(caller()))
	assert.Equal(t, "open", access(s.request), "signed out")
	require.NoError(t, s.svc.ChangePassword(caller(), testPassword, "second correct horse"))
	assert.Equal(t, "open", access(s.request), "a new password")
	ctx := caller()
	_, err := s.svc.UpdateProfile(ctx, "staff", "new@example.com", "second correct horse")
	require.NoError(t, err)
	require.NoError(t, s.svc.ConfirmEmailChange(ctx, emailChangeToken(t, s.q, "new@example.com")))
	assert.Equal(t, "open", access(s.request), "a new email")

	require.NoError(t, s.svc.ResetPassword(t.Context(), s.resetToken(t), "third correct horse"))
	assert.Equal(t, []string{"requester_signed_out", "open"}, []string{access(s.request), access(ofKim)})
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM membership WHERE support_request_id IS NULL AND disabled_at IS NOT NULL"))
}

// TestResetEndsAccessFirst: a password reset locks the temporary membership before the
// sign-ins, unlike the end of a membership at home (support_access_over).
func TestResetEndsAccessFirst(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	sessionIn(t, s.svc, s.pool, s.staff, s.home)
	raw := s.resetToken(t)
	require.NoError(t, lockedDuring(t, s.pool, func() error { return s.svc.ResetPassword(context.Background(), raw, "new correct horse") }, "",
		lock("SELECT FROM user_session WHERE user_id = $1 FOR UPDATE", s.staff),
		func(pgx.Tx) error {
			_, err := s.pool.Exec(t.Context(), "SELECT FROM membership WHERE support_request_id = $1 FOR UPDATE NOWAIT", s.request)
			assert.ErrorContains(t, err, "55P03", "the reset has it")
			return nil
		}))
	assert.Zero(t, sessionsOf(t, s.pool, s.staff))
}

// TestResetWhileBusy: a reset that cannot end the access in time says so and changes
// nothing, and the link still works.
func TestResetWhileBusy(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	raw := s.resetToken(t)
	reset := func() error {
		_, err := newAuthClient(t, s.svc).ResetPassword(context.Background(), connect.NewRequest(&werbotv1.ResetPasswordRequest{Token: raw, NewPassword: "new correct horse"}))
		return err
	}
	tx, err := s.pool.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // a no-op after the first one
	require.NoError(t, lock("SELECT FROM membership WHERE support_request_id = $1 FOR UPDATE", s.request)(tx))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(reset()))
	require.NoError(t, tx.Rollback(t.Context()))
	assert.Equal(t, "open", dbtest.SupportState(t, s.pool, s.request))
	require.NoError(t, reset(), "the same link")
	assert.Equal(t, "requester_signed_out", dbtest.SupportState(t, s.pool, s.request))
}

// refusals are the answers of the identity provider of home about staff after which home
// signs them out without disabling them.
var refusals = map[string]func(s supportStand) error{
	"refused refresh token": func(s supportStand) error {
		return s.svc.RevokeUserSessions(context.Background(), s.home, s.staff, "idp")
	},
	"inactive last owner": func(s supportStand) error {
		return s.svc.RecheckConnectors(context.Background(), time.Hour, 10)
	},
}

// newRefusedStand is a stand on which every one of refusals works. staff has the access
// and a session at home; toCustomer switches from it.
func newRefusedStand(t *testing.T) (s supportStand, toCustomer func() error) {
	t.Helper()
	s = newSupportStand(t)
	s.exec(t, "UPDATE membership SET role = 'owner' WHERE org_id = $1 AND user_id = $2", s.home, s.staff)
	require.NoError(t, s.svc.cfg.Connectors.Add(&fakeConnector{kind: "ldap", recheck: answer(sdk.RecheckResult{}, nil),
		links: []sdk.ExternalLink{{Ref: IdPRef{OrgID: s.home, IdPID: uuid.New()}, UserID: s.staff, Subject: "staff"}}}))
	s.grant(t, s.request)
	token := sessionIn(t, s.svc, s.pool, s.staff, s.home)
	s.freshFactor(t)
	caller := principal.With(context.Background(), sessionOf(t, s.svc, token))
	return s, func() error { _, err := s.svc.SwitchOrganization(caller, s.customer, "test"); return err }
}

// TestRefusedByProvider: staff loses the access with the sign-out at home, and nobody
// else does.
func TestRefusedByProvider(t *testing.T) {
	for name, refuse := range refusals {
		t.Run(name, func(t *testing.T) {
			s, _ := newRefusedStand(t)
			other := dbtest.SupportBy(t, s.pool, seedUser(t, s.pool, s.home, "kim", principal.RoleMember))
			require.NoError(t, refuse(s))
			assert.Equal(t, []string{"requester_signed_out", "open"}, []string{dbtest.SupportState(t, s.pool, s.request), dbtest.SupportState(t, s.pool, other)})
			assert.Zero(t, sessionsOf(t, s.pool, s.staff))
			assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND disabled_at IS NULL", s.home, s.staff))
		})
	}
}

// TestRefusedByProviderMeetsSwitch: the sign-out and a switch of staff to the customer
// at the same time: whichever comes second waits for the first, there is no deadlock,
// and no access is left. The sign-ins are locked before the temporary membership.
func TestRefusedByProviderMeetsSwitch(t *testing.T) {
	for name, refuse := range refusals {
		t.Run(name+" first", func(t *testing.T) {
			s, toCustomer := newRefusedStand(t)
			deps, done := s.deps.deps(), make(chan error, 1)
			deps.EndSessionRuns = func(ctx context.Context, _ pgx.Tx, _ []uuid.UUID, _ string) error {
				_, err := s.pool.Exec(ctx, "SELECT FROM membership WHERE support_request_id = $1 FOR SHARE NOWAIT", s.request)
				assert.NoError(t, err, "the sign-out takes it at the commit")
				go func() { done <- toCustomer() }()
				endsOrWaits(t, s.pool, done)
				assert.Empty(t, done, "it waits")
				return nil
			}
			s.svc.SetDeprovisionDeps(deps)
			require.NoError(t, refuse(s))
			require.ErrorIs(t, <-done, errOrgNotFound)
			assert.Equal(t, "requester_signed_out", dbtest.SupportState(t, s.pool, s.request))
			assert.Zero(t, sessionsOf(t, s.pool, s.staff))
		})
		t.Run("switch before "+name, func(t *testing.T) {
			s, toCustomer := newRefusedStand(t)
			signedOut := make(chan error, 1)
			require.NoError(t, lockedDuring(t, s.pool, toCustomer, "", lock("SELECT FROM user_session WHERE user_id = $1 FOR UPDATE", s.staff),
				func(pgx.Tx) error { // the switch waits for its old session
					go func() { signedOut <- refuse(s) }()
					login := dbtest.LoginPool(t, s.pool)
					require.Eventually(t, func() bool {
						return count(t, login, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") == 2
					}, 10*time.Second, 10*time.Millisecond, "the sign-out waits too")
					return nil
				}))
			require.NoError(t, <-signedOut)
			assert.Equal(t, "requester_signed_out", dbtest.SupportState(t, s.pool, s.request))
			require.ErrorIs(t, toCustomer(), errOrgNotFound)
		})
	}
}
