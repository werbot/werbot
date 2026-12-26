package supportaccess

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// changes are the ways in which an owner or a provider changes gone, a regular member of a.
var changes = map[string]func(ctx context.Context, s *stand, gone uuid.UUID) error{
	"removed": func(ctx context.Context, s *stand, gone uuid.UUID) error {
		return s.ids.RemoveMember(principal.With(ctx, owner(s.a.ID, s.a.Owner)), gone)
	},
	"another role": func(ctx context.Context, s *stand, gone uuid.UUID) error {
		return s.ids.UpdateMemberRole(principal.With(ctx, owner(s.a.ID, s.a.Owner)), gone, principal.RoleAdmin)
	},
	"disabled": func(ctx context.Context, s *stand, gone uuid.UUID) error {
		return dbx.System(ctx, s.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
			return s.ids.Deprovision(ctx, tx, s.a.ID, gone, identity.ReasonSCIM, "scim:1")
		})
	},
	"signed out": func(ctx context.Context, s *stand, gone uuid.UUID) error {
		return dbx.System(ctx, s.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
			return s.ids.RevokeSessions(ctx, tx, s.a.ID, gone, identity.ReasonIdP)
		})
	},
	wholeAccount: func(ctx context.Context, s *stand, gone uuid.UUID) error {
		return dbx.System(ctx, s.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
			var email string
			if err := tx.QueryRow(ctx, "SELECT email FROM users WHERE id = $1", gone).Scan(&email); err != nil {
				return errors.Join(err, apperr.ErrNotFound) // deleted meanwhile
			}
			_, err := s.ids.DeleteUser(ctx, tx, email)
			return err
		})
	},
}

// floodOf is a flood of session starts of user, a regular member of org.
func (s *stand) floodOf(t *testing.T, org, user uuid.UUID, servers ...*pgxpool.Pool) (w *starter, stop func()) {
	t.Helper()
	by := *s
	by.staff = user
	w = by.newStarter(t, org, servers...)
	return w, w.flood(t)
}

// TestMemberStartsDoNotHoldUpAChange: a regular member keeps nobody from being removed,
// changed, signed out or deleted by session starts that overlap on two servers, neither
// themself nor, as an owner, somebody else.
func TestMemberStartsDoNotHoldUpAChange(t *testing.T) {
	for name, change := range changes {
		for who, byOwner := range map[string]bool{"their own": false, "of an owner": true} {
			t.Run(name+", starts "+who, func(t *testing.T) {
				s := newLossStand(t)
				s.linger(t)
				gone := dbtest.User(t, s.pool, s.a.ID, principal.RoleMember)
				busy := gone
				if byOwner {
					busy = s.second
				}
				w, stop := s.floodOf(t, s.a.ID, busy, s.server(t, floodWorkers/2), s.server(t, floodWorkers/2))
				defer stop()
				const sessions = "SELECT count(*) FROM audit_event WHERE org_id = $1 AND actor_user_id = $2 AND action = 'session.start'"
				require.Positive(t, one[int](t, s, sessions, s.a.ID, busy), "control: sessions have started")

				ctx, cancel := context.WithTimeout(t.Context(), revokeWithin)
				defer cancel()
				begin := time.Now()
				require.NoError(t, change(ctx, s, gone))
				t.Logf("it took %v beside %d starts", time.Since(begin), w.done.Load())
				ends := !byOwner && name != "another role" && name != "signed out"
				open, after := one[int](t, s, sessions, s.a.ID, busy), w.done.Load()
				require.Eventually(t, func() bool { return w.done.Load() > after+3*floodWorkers }, 20*time.Second, time.Millisecond, "the starts went on")
				if now := one[int](t, s, sessions, s.a.ID, busy); ends {
					assert.Equal(t, open, now, "no session starts after the end")
				} else {
					assert.Greater(t, now, open, "control: whoever stays goes on")
				}
			})
		}
	}
}

// startHeld begins a session start of user in a that keeps its transaction until free. A
// start that waits for a lock has not begun yet: held says when it has.
func (s *stand) startHeld(t *testing.T, w *starter, user uuid.UUID) (held <-chan struct{}, free func() error) {
	t.Helper()
	st := w.start
	st.UserID = user
	begun, let, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	goOn := sync.OnceFunc(func() { close(let) })
	t.Cleanup(goOn) // before the pool is closed, also after a failure
	st.Guard = func(context.Context, pgx.Tx) error { close(begun); <-let; return nil }
	go func() {
		at, err := w.servers[0].Now(context.Background())
		if st.AuthAt = at; err == nil {
			_, err = w.servers[0].Start(context.Background(), st)
		}
		done <- err
	}()
	return begun, func() error { goOn(); return <-done }
}

// inQueue counts who waits for the queue of user in org, or of the account (uuid.Nil).
func (s *stand) inQueue(t *testing.T, org, user uuid.UUID) int {
	t.Helper()
	return one[int](t, s, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
		AND ((classid::bigint << 32) | objid::bigint) = support_end_queue($1, $2)`, org, user)
}

// TestDeletionAndStartQueueForTheAccount: a session start and the deletion of the same
// account wait for each other in the queue of the account, whose organization is the nil
// UUID: a NULL there would be no lock at all. A start that comes after the deletion does
// not pass it and is refused.
func TestDeletionAndStartQueueForTheAccount(t *testing.T) {
	s := newLossStand(t)
	gone := dbtest.User(t, s.pool, s.a.ID, principal.RoleMember)
	require.True(t, one[bool](t, s, "SELECT support_end_queue($1, $2) IS NOT NULL", uuid.Nil, gone))
	w := s.newStarterOf(t, gone)

	first, free := s.startHeld(t, w, gone)
	<-first
	deleted := s.started(t, func() error { return changes[wholeAccount](context.Background(), s, gone) })
	assert.Equal(t, 1, s.inQueue(t, uuid.Nil, gone), "the deletion waits for the start")
	second, freeSecond := s.startHeld(t, w, gone)
	s.waiters(t, 2)
	assert.Equal(t, 2, s.inQueue(t, uuid.Nil, gone), "the next start waits behind it")
	require.NoError(t, free())
	require.NoError(t, <-deleted)
	require.Error(t, freeSecond())
	assert.Empty(t, second, "it was refused before its session")
	assert.Zero(t, one[int](t, s, "SELECT count(*) FROM session WHERE user_id = $1", gone))
}

// TestMemberJoinsBesideAChange: whoever becomes an owner, or the member to be changed,
// after a change has read whom to queue for, is changed or waited for all the same, and
// there is no deadlock with a start of that person.
func TestMemberJoinsBesideAChange(t *testing.T) {
	for name, role := range map[string]string{"an owner": principal.RoleOwner, "the member": principal.RoleMember} {
		t.Run(name, func(t *testing.T) {
			s := newLossStand(t)
			joins := dbtest.User(t, s.pool, s.home, principal.RoleMember)
			gone := joins
			if role == principal.RoleOwner {
				gone = s.a.Member
			}
			w := s.newStarterOf(t, s.a.Owner)

			held, free := s.startHeld(t, w, s.a.Owner)
			<-held
			changed := s.started(t, func() error { return changes["removed"](context.Background(), s, gone) })
			require.Equal(t, 1, s.inQueue(t, s.a.ID, s.a.Owner), "it has read the owners and waits for one")
			s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, $3)", s.a.ID, joins, role)
			next, freeNext := s.startHeld(t, w, joins)
			<-next
			require.NoError(t, free())
			s.waiters(t, 1)
			assert.Empty(t, changed, "it waits for the start of who has joined")
			require.NoError(t, freeNext())
			require.NoError(t, <-changed)
			assert.Zero(t, one[int](t, s, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2", s.a.ID, gone))
		})
	}
}

// newStarterOf is newStarter for user in a.
func (s *stand) newStarterOf(t *testing.T, user uuid.UUID) *starter {
	t.Helper()
	by := *s
	by.staff = user
	return by.newStarter(t, s.a.ID, s.server(t, 4))
}
