package identity

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// switchStand is a signInStand whose bob is signed in at Home (session token)
// and switches to its organization.
type switchStand struct {
	signInStand
	token string
	p     principal.Principal
}

func newSwitchStand(t *testing.T, role string, sso bool) switchStand {
	t.Helper()
	s := switchStand{signInStand: newSignInStand(t, role, sso, false)}
	home := seedOrg(t, s.pool, "Home")
	join(t, s.pool, home, s.bob, principal.RoleMember)
	s.token = sessionIn(t, s.svc, s.pool, s.bob, home)
	s.p = sessionOf(t, s.svc, s.token)
	return s
}

// commit switches; hold does it in a transaction the test keeps open.
func (s switchStand) commit() error {
	_, err := s.svc.SwitchOrganization(principal.With(context.Background(), s.p), s.org, "test")
	return err
}

func (s switchStand) hold(tx pgx.Tx) error {
	return opened(s.svc.switchSession(context.Background(), tx, s.p, s.org, "test"))
}

// switched checks that the held switch committed.
func (s switchStand) switched(t *testing.T) {
	t.Helper()
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE data->>'method' = 'switch'"), "control: the switch committed")
}

// TestSwitchDuringPolicyChange: a switch that meets sso_enforced turned on, or
// the demotion of the owner who switches, leaves no session in the
// organization, whichever commits first.
func TestSwitchDuringPolicyChange(t *testing.T) {
	for name, c := range policyChanges {
		t.Run(name+", change first", func(t *testing.T) {
			s := newSwitchStand(t, c.role, c.sso)
			err := lockedDuring(t, s.pool, s.commit, "", func(tx pgx.Tx) error { return c.hold(t, s.signInStand, tx) }, nothing)
			require.ErrorIs(t, err, ErrSSORequired)
			assert.True(t, liveSession(t, s.svc, s.token), "the old session goes on")
			assert.Equal(t, 1, sessionsOf(t, s.pool, s.bob))
		})
		t.Run(name+", switch first", func(t *testing.T) {
			s := newSwitchStand(t, c.role, c.sso)
			require.NoError(t, lockedDuring(t, s.pool, func() error { return c.commit(s.signInStand) }, "", s.hold, nothing))
			s.switched(t)
			assert.Zero(t, sessionsOf(t, s.pool, s.bob), "the change waits and ends the new session")
		})
	}
}

// TestSwitchDuringMemberRemoval: the same for the removal of the member.
func TestSwitchDuringMemberRemoval(t *testing.T) {
	t.Run("removal first", func(t *testing.T) {
		s := newSwitchStand(t, principal.RoleMember, false)
		err := lockedDuring(t, s.pool, s.commit, "the removal ends without a deadlock",
			lock("SELECT 1 FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", s.org, s.bob),
			lock("DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.org, s.bob))
		require.ErrorIs(t, err, errOrgNotFound)
		assert.True(t, liveSession(t, s.svc, s.token))
		assert.Equal(t, 1, sessionsOf(t, s.pool, s.bob))
	})
	t.Run("switch first", func(t *testing.T) {
		s := newSwitchStand(t, principal.RoleMember, false)
		require.NoError(t, lockedDuring(t, s.pool, func() error { return s.svc.RemoveMember(s.ctx, s.bob) }, "", s.hold, nothing))
		s.switched(t)
		assert.Zero(t, sessionsOf(t, s.pool, s.bob))
	})
}

// TestSwitchDuringAccountDeletion: the same for the deletion of the account.
func TestSwitchDuringAccountDeletion(t *testing.T) {
	remove := func(s switchStand, tx pgx.Tx) error {
		_, err := s.svc.DeleteUser(s.ctx, tx, "bob@example.com")
		return err
	}
	gone := func(t *testing.T, s switchStand) {
		t.Helper()
		assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", s.bob))
		assert.Zero(t, sessionsOf(t, s.pool, s.bob))
	}
	t.Run("deletion first", func(t *testing.T) {
		s := newSwitchStand(t, principal.RoleMember, false)
		err := lockedDuring(t, s.pool, s.commit, "the deletion ends without a deadlock",
			func(tx pgx.Tx) error { return ensureDeletable(s.ctx, newStore(tx), s.bob) },
			func(tx pgx.Tx) error { return remove(s, tx) })
		require.ErrorIs(t, err, errOrgNotFound)
		gone(t, s)
	})
	t.Run("switch first", func(t *testing.T) {
		s := newSwitchStand(t, principal.RoleMember, false)
		require.NoError(t, lockedDuring(t, s.pool, func() error {
			return pgx.BeginFunc(s.ctx, s.pool, func(tx pgx.Tx) error { return remove(s, tx) })
		}, "", s.hold, nothing))
		s.switched(t)
		gone(t, s)
	})
}

// TestSwitchDuringNewPassword: a new password ends every session of the user
// but the one that set it, also the one a switch is opening; a session that
// ended first does not switch.
func TestSwitchDuringNewPassword(t *testing.T) {
	const next = "another horse battery"
	t.Run("switch before a reset", func(t *testing.T) {
		s := newSwitchStand(t, principal.RoleMember, false)
		require.NoError(t, s.svc.RequestPasswordReset(t.Context(), "bob@example.com"))
		mails := s.svc.emails.(*dbtest.Mails).Of("password_reset")
		raw := strings.TrimPrefix(mails[0].Data["url"], resetURLPrefix)
		require.NoError(t, lockedDuring(t, s.pool, func() error { return s.svc.ResetPassword(context.Background(), raw, next) }, "", s.hold, nothing))
		s.switched(t)
		assert.Zero(t, sessionsOf(t, s.pool, s.bob))
	})
	t.Run("switch before a change", func(t *testing.T) {
		s := newSwitchStand(t, principal.RoleMember, false)
		other := sessionIn(t, s.svc, s.pool, s.bob, s.org)
		ctx := principal.With(context.Background(), sessionOf(t, s.svc, other))
		require.NoError(t, lockedDuring(t, s.pool, func() error { return s.svc.ChangePassword(ctx, testPassword, next) }, "", s.hold, nothing))
		s.switched(t)
		assert.Equal(t, 1, sessionsOf(t, s.pool, s.bob))
		assert.True(t, liveSession(t, s.svc, other), "the session that changed it")
	})
	t.Run("reset first", func(t *testing.T) {
		s := newSwitchStand(t, principal.RoleMember, false)
		err := lockedDuring(t, s.pool, s.commit, "", func(tx pgx.Tx) error { // as ResetPassword
			st := newStore(tx)
			if err := st.UpdateUserPassword(s.ctx, dbq.UpdateUserPasswordParams{ID: s.bob, PasswordHash: testPasswordHash()}); err != nil {
				return err
			}
			return st.DeleteUserSessions(s.ctx, s.bob)
		}, nothing)
		require.ErrorIs(t, err, apperr.ErrUnauthenticated)
		assert.Zero(t, sessionsOf(t, s.pool, s.bob))
	})
}

// TestParallelSwitches: of several switches of one session one succeeds; the
// others find it ended.
func TestParallelSwitches(t *testing.T) {
	s := newSwitchStand(t, principal.RoleMember, false)
	third := seedOrg(t, s.pool, "Third")
	join(t, s.pool, third, s.bob, principal.RoleMember)
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			org := []uuid.UUID{s.org, third}[i%2]
			_, errs[i] = s.svc.SwitchOrganization(principal.With(context.Background(), s.p), org, "test")
		})
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
			continue
		}
		require.ErrorIs(t, err, apperr.ErrUnauthenticated)
	}
	assert.Equal(t, 1, ok)
	assert.False(t, liveSession(t, s.svc, s.token))
	assert.Equal(t, 1, sessionsOf(t, s.pool, s.bob))
}

// TestLoginDuringSwitch: a password login of the user does not wait for a switch.
func TestLoginDuringSwitch(t *testing.T) {
	s := newSwitchStand(t, principal.RoleMember, false)
	tx, err := s.pool.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck // a no-op after Commit
	require.NoError(t, s.hold(tx))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = s.svc.Login(ctx, "bob@example.com", testPassword, "test")
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	assert.Equal(t, 2, sessionsOf(t, s.pool, s.bob))
}

// TestSwitchesOfTwoSessionsDoNotWait: nor does a switch of another session of
// the user.
func TestSwitchesOfTwoSessionsDoNotWait(t *testing.T) {
	s := newSwitchStand(t, principal.RoleMember, false)
	other := sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.bob, s.p.OrgID))
	tx, err := s.pool.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck // a no-op after Commit
	require.NoError(t, s.hold(tx))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = s.svc.SwitchOrganization(principal.With(ctx, other), s.org, "test")
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	assert.Equal(t, 2, sessionsOf(t, s.pool, s.bob))
}
