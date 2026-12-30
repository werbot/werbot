package supportaccess

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// halfEnded is an access with a live session that an owner (revoked) or staff (ended)
// has ended on a server that stopped then: the clean-up is still to do.
func (s *stand) halfEnded(t *testing.T, status string) (r Request, session uuid.UUID) {
	t.Helper()
	r = s.active(t)
	session = s.live(t, s.a.ID, s.staff)
	s.exec(t, "UPDATE session SET support_request_id = $2 WHERE id = $1", session, r.ID)
	c := map[string]closing{statusRevoked: {status: statusRevoked, verb: "revoke", by: &s.a.Owner},
		statusEnded: {status: statusEnded, verb: "end", by: &s.staff, reason: "ended", both: true}}[status]
	require.NoError(t, s.firstStep(t, r, c))
	require.Equal(t, statusActive, s.now(t, r.ID).Status, "control: nobody has closed it")
	return r, session
}

func (s *stand) firstStep(t *testing.T, r Request, c closing) error {
	t.Helper()
	return s.system(func(tx pgx.Tx) error {
		_, err := endMember(t.Context(), tx, r.ID, func(Request) bool { return true }, nil, c)
		return err
	})
}

// TestEndedBeforeCleanUp: with the first step the access is over, everybody reads how it
// ended, and the job finds its sessions. An owner or the person who ends it once more is
// refused at once, also when somebody has the account. Whoever closes the request then
// keeps how it ended and writes no second event.
func TestEndedBeforeCleanUp(t *testing.T) {
	refused := func(end func(s *stand, r Request) (Request, error)) func(*testing.T, *stand, Request) error {
		return func(t *testing.T, s *stand, r Request) error {
			release := s.hold(t, "SELECT FROM users WHERE id = $2 AND $1::uuid IS NOT NULL FOR UPDATE", s.a.ID)
			defer release()
			begin := time.Now()
			_, err := end(s, r)
			require.ErrorIs(t, err, ErrNotActive)
			assert.Less(t, time.Since(begin), cleanUpWait)
			return nil
		}
	}
	for name, closes := range map[string]func(t *testing.T, s *stand, r Request) error{
		"job": func(_ *testing.T, s *stand, _ Request) error { return s.svc.Expire(context.Background()) },
		"another owner": refused(func(s *stand, r Request) (Request, error) {
			return s.svc.Revoke(context.Background(), owner(s.a.ID, s.second), r.ID)
		}),
		"end": refused(func(s *stand, r Request) (Request, error) {
			return s.svc.End(context.Background(), principal.Principal{UserID: s.staff}, r.ID)
		}),
		"asks again":           func(_ *testing.T, s *stand, _ Request) error { _, err := s.create(s.ask()); return err },
		"organization deleted": func(t *testing.T, s *stand, _ Request) error { return s.deleteOrg(t, s.ids.RevokeOrgSessions) },
		"account deleted": func(_ *testing.T, s *stand, r Request) error {
			return s.system(func(tx pgx.Tx) error { return s.svc.AccountDeleted(context.Background(), tx, *r.RequestedBy) })
		},
	} {
		for status, event := range map[string]string{statusRevoked: "support_access.revoke", statusEnded: "support_access.end"} {
			t.Run(status+", "+name, func(t *testing.T) {
				t.Parallel()
				s := newLossStand(t)
				r, session := s.halfEnded(t, status)
				_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
				require.Error(t, err)
				for _, p := range []principal.Principal{owner(s.a.ID, s.a.Owner), {UserID: s.staff}} {
					for ask, n := range map[string]int{"": 1, status: 1, statusActive: 0} {
						got, err := s.svc.List(t.Context(), p, p.OrgID != s.a.ID, ask)
						require.NoError(t, err)
						require.Len(t, got, n)
						if n > 0 {
							assert.Equal(t, status, got[0].Status)
							assert.WithinDuration(t, time.Now(), got[0].ExpiresAt, time.Minute, "when it was over")
						}
					}
				}
				require.NoError(t, s.system(func(tx pgx.Tx) error {
					left, err := dbq.New(tx).SessionsLeft(t.Context())
					require.Len(t, left, 1)
					return err
				}))

				require.NoError(t, closes(t, s, r))
				require.NoError(t, s.svc.Expire(t.Context()))
				assert.Equal(t, status, s.now(t, r.ID).Status)
				assert.Zero(t, s.members(t, r))
				assert.Equal(t, []string{event}, s.endsOf(t, r))
				assert.Equal(t, reasonEnded, s.asked(t, session))
				assert.True(t, one[bool](t, s, "SELECT bool_and(e.created_at = r.expires_at) FROM audit_event e JOIN support_access_request r ON r.id::text = e.target_id WHERE e.action ~ $1", event+"$"), "the event has the time of the end")
			})
		}
	}
}

// TestRevokeNotInTime: when the first step does not get through, the owner is told so,
// and the access is as it was.
func TestRevokeNotInTime(t *testing.T) {
	s := newStand(t)
	r := s.active(t)
	release := s.hold(t, heldQueue, s.a.ID)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, err := s.svc.Revoke(ctx, owner(s.a.ID, s.a.Owner), r.ID)
	require.Error(t, err)
	release()
	assert.Equal(t, r, s.now(t, r.ID))
	assert.Empty(t, s.endsOf(t, r))
	_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.NoError(t, err)
}

// TestRevokeAsksBesideHeldAccount: Revoke asks the live sessions to end itself, also while
// somebody has the account of the person.
func TestRevokeAsksBesideHeldAccount(t *testing.T) {
	s := newLossStand(t)
	r := s.active(t)
	session := s.live(t, s.a.ID, s.staff)
	s.exec(t, "UPDATE session SET support_request_id = $2 WHERE id = $1", session, r.ID)
	defer s.hold(t, "SELECT FROM users WHERE id = $2 AND $1::uuid IS NOT NULL FOR UPDATE", s.a.ID)()
	_, err := s.svc.Revoke(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, s.members(t, r), "control: the clean-up is held up")
	assert.Equal(t, reasonEnded, s.asked(t, session))
}

// TestRevokeAfterTheEnd: an access that is over by another way needs no turn in the
// queue: the first step answers at once. When the second one is held up, the answer is
// that the access is not active, and the job closes the request. Else Revoke closes it.
func TestRevokeAfterTheEnd(t *testing.T) {
	for name, over := range map[string]func(s *stand, tx pgx.Tx) error{
		"disabled at home": losses["disabled"],
		"SCIM of the customer": func(s *stand, tx pgx.Tx) error {
			return s.ids.Deprovision(context.Background(), tx, s.a.ID, s.staff, identity.ReasonSCIM, "scim:1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLossStand(t)
			r := s.active(t)
			require.NoError(t, s.system(func(tx pgx.Tx) error { return over(s, tx) }))
			release := s.hold(t, heldQueue, s.a.ID)
			begin := time.Now()
			require.NoError(t, s.firstStep(t, r, closing{status: statusRevoked}))
			assert.Less(t, time.Since(begin), cleanUpWait)
			revoke := func() (Request, error) { return s.svc.Revoke(t.Context(), owner(s.a.ID, s.a.Owner), r.ID) }
			_, err := revoke()
			require.ErrorIs(t, err, ErrNotActive)
			assert.Equal(t, r, s.now(t, r.ID), "nothing has changed")
			assert.Empty(t, s.endsOf(t, r))
			release()
			got, err := revoke()
			require.NoError(t, err)
			assert.Equal(t, statusRevoked, got.Status)
			assert.Len(t, s.endsOf(t, r), 1)
		})
	}
}

// TestRevokeRereadsOwner: an owner who loses the role while the revoke waits is refused
// after it, and nothing has changed. While the loss is not committed it does not hold up
// the revoke, which then counts as the one that came first.
func TestRevokeRereadsOwner(t *testing.T) {
	for _, change := range []string{"role = 'admin'", "disabled_at = now(), disabled_reason = 'scim'"} {
		s := newStand(t)
		r := s.active(t)
		revoke := func() error {
			_, err := s.svc.Revoke(context.Background(), owner(s.a.ID, s.second), r.ID)
			return err
		}
		lose := "UPDATE membership SET " + change + " WHERE org_id = $1 AND user_id = $2"
		before, release := s.all(t), s.hold(t, heldQueue, s.a.ID)
		done := s.started(t, revoke)
		require.Empty(t, done, "control: it waits")
		s.exec(t, lose, s.a.ID, s.second)
		release()
		require.ErrorIs(t, <-done, apperr.ErrPermissionDenied)
		assert.Equal(t, before, s.all(t))
		assert.Equal(t, r, s.now(t, r.ID))

		s.exec(t, "UPDATE membership SET role = 'owner', disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1 AND user_id = $2", s.a.ID, s.second)
		tx, err := s.sys.Begin(t.Context())
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), lose, s.a.ID, s.second)
		require.NoError(t, err)
		require.NoError(t, revoke())
		require.NoError(t, tx.Commit(t.Context()))
		assert.Equal(t, statusRevoked, s.now(t, r.ID).Status)
	}
}
