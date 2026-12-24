package identity

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// endAll is DeprovisionDeps.EndSupportAccess as the service of support access has to
// do it: the access ends, then every open request of the account closes. ended
// counts the calls; the account and its memberships are there at each.
func (s supportStand) endAll(ended *int) func(context.Context, pgx.Tx, uuid.UUID) error {
	return func(ctx context.Context, tx pgx.Tx, user uuid.UUID) error {
		*ended++
		var there bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)", user).Scan(&there); err != nil || !there {
			return errors.Join(err, errors.New("the account is gone already"))
		}
		rows, err := tx.Query(ctx, "SELECT id FROM support_access_request WHERE requested_by = $1 AND status IN ('pending', 'active')", user)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.svc.RemoveSupportMember(ctx, tx, s.customer, user, id); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE support_access_request SET status = CASE status WHEN 'active' THEN 'ended' ELSE 'expired' END
			WHERE id = ANY($1)`, ids)
		return err
	}
}

// wire makes the deletion of an account end its support access.
func (s supportStand) wire(ended *int) {
	deps := s.deps.deps()
	deps.EndSupportAccess = s.endAll(ended)
	s.svc.SetDeprovisionDeps(deps)
}

func (s supportStand) requestStatus(t *testing.T, id uuid.UUID) (status string) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT status FROM support_access_request WHERE id = $1", id).Scan(&status))
	return status
}

// secondAdmin lets the account of staff go: it is not the last instance admin.
func (s supportStand) secondAdmin(t *testing.T) {
	t.Helper()
	setInstanceAdmin(t, s.pool, seedUser(t, s.pool, s.home, "ann", principal.RoleOwner), true)
}

// purge deletes home as the last step of its purge does, and staff with it.
func (s supportStand) purge() (deleted int, err error) {
	ctx := context.Background()
	err = dbx.System(ctx, s.svc.pool, dbx.ReasonPurge, func(tx pgx.Tx) error {
		if err := orgstate.LockInstallation(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM organization WHERE id = $1", s.home); err != nil {
			return err
		}
		deleted, err = s.svc.DeleteOrphanedAccounts(ctx, tx, []uuid.UUID{s.staff})
		return err
	})
	return deleted, err
}

// TestDeleteAccountEndsSupportAccess: whoever deletes the account of staff, the
// access ends first: the sessions there are asked to end, the customer keeps the
// request and has no event of a removed member. When the end fails nothing is
// deleted.
func TestDeleteAccountEndsSupportAccess(t *testing.T) {
	for name, remove := range map[string]func(*testing.T, supportStand) error{
		"instance admin": func(t *testing.T, s supportStand) error {
			_, err := deleteUser(t.Context(), s.svc, staffEmail)
			return err
		},
		"the person": func(t *testing.T, s supportStand) error {
			ctx := principal.With(t.Context(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.staff, s.home)))
			return s.svc.ConfirmAccountDeletion(ctx, deletionToken(ctx, t, s.svc, s.q))
		},
		"purge": func(t *testing.T, s supportStand) error {
			setInstanceAdmin(t, s.pool, s.staff, false) // an instance admin outlives the purge
			_, err := s.purge()
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSupportStand(t)
			s.secondAdmin(t)
			s.grant(t, s.request)
			var ended int
			s.wire(&ended)
			s.deps.fail = "terminate"
			require.ErrorContains(t, remove(t, s), "terminate failed")
			require.Equal(t, 1, s.members(t))
			require.Equal(t, "active", s.requestStatus(t, s.request))

			s.deps.fail, s.deps.calls, ended = "", nil, 0
			require.NoError(t, remove(t, s))
			assert.Equal(t, 1, ended)
			require.Len(t, s.deps.calls, 1)
			assert.Equal(t, []any{s.customer, s.staff, TerminateReasonSupport}, []any{s.deps.calls[0].org, s.deps.calls[0].user, s.deps.calls[0].reason})
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", s.staff))
			assert.Equal(t, 1, count(t, s.pool, `SELECT count(*) FROM support_access_request WHERE id = $1 AND status = 'ended'
				AND requested_by IS NULL AND requester_email = '' AND requester_name <> ''`, s.request))
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'member.remove'", s.customer))
			assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1", s.customer), "olga stays")
		})
	}
}

// TestDeleteOrphanedAccountsWithRequest: the purge of the only organization of staff
// deletes the account whatever became of the request in the customer's organization,
// which keeps it. Without the end of the access the database refuses.
func TestDeleteOrphanedAccountsWithRequest(t *testing.T) {
	for _, status := range []string{"pending", "active", "ended", "revoked", "denied", "expired", "approved"} {
		t.Run(status, func(t *testing.T) {
			s, want := newSupportStand(t), status
			setInstanceAdmin(t, s.pool, s.staff, false)
			switch status {
			case "pending":
				want = "expired"
			case "active":
				s.grant(t, s.request)
				want = "ended"
			default:
				s.exec(t, "UPDATE support_access_request SET status = $2, started_at = now() WHERE id = $1", s.request, status)
			}
			if want != status {
				_, err := s.purge()
				require.ErrorContains(t, err, "support_access_request_account", "control: not wired")
			}
			var ended int
			s.wire(&ended)
			n, err := s.purge()
			require.NoError(t, err)
			assert.Equal(t, []int{1, 1}, []int{n, ended})
			assert.Equal(t, want, s.requestStatus(t, s.request))
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", s.staff))
			assert.Zero(t, s.members(t))
		})
	}
}

// TestSupportEndWaitsForRunStart: the access ends while a run of an agent of staff
// starts: the end locks the agents before its cascade reaches their sessions, so the
// start still locks its session, and the end comes after it.
func TestSupportEndWaitsForRunStart(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	agent, session := agentSession(t, s.pool, s.customer, s.staff)
	require.NoError(t, runStartDuring(t, s.pool, agent, session, func() error { return s.end(s.request) }))
	assert.Zero(t, s.members(t))
	assert.Equal(t, "ended", s.requestStatus(t, s.request))
}

// TestSupportEndMeetsDeletion: a revoke and a deletion of the account at the same
// time: whichever comes second waits for the account and finds nothing left to end;
// neither runs into a deadlock.
func TestSupportEndMeetsDeletion(t *testing.T) {
	stand := func(t *testing.T) supportStand {
		s := newSupportStand(t)
		s.secondAdmin(t)
		s.grant(t, s.request)
		s.wire(new(int))
		return s
	}
	check := func(t *testing.T, s supportStand, err error) {
		t.Helper()
		require.NoError(t, err)
		assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", s.staff))
		assert.Equal(t, "ended", s.requestStatus(t, s.request))
		assert.Len(t, s.deps.calls, 1, "one end of the sessions")
	}
	t.Run("revoke first", func(t *testing.T) {
		s := stand(t)
		err := lockedDuring(t, s.pool, func() error { _, err := deleteUser(context.Background(), s.svc, staffEmail); return err }, "the revoke ends",
			func(tx pgx.Tx) error { return newStore(tx).LockUser(t.Context(), s.staff) },
			func(tx pgx.Tx) error { return s.endIn(t.Context(), tx, s.request) })
		check(t, s, err)
	})
	t.Run("deletion first", func(t *testing.T) {
		s := stand(t)
		err := lockedDuring(t, s.pool, func() error { return s.end(s.request) }, "the deletion ends",
			func(tx pgx.Tx) error { return ensureDeletable(t.Context(), tx, s.staff) },
			func(tx pgx.Tx) error { _, err := s.svc.DeleteUser(t.Context(), tx, staffEmail); return err })
		check(t, s, err)
	})
	t.Run("the account before the membership", func(t *testing.T) {
		s := stand(t)
		require.NoError(t, lockedDuring(t, s.pool, func() error { return s.end(s.request) }, "the membership is free",
			func(tx pgx.Tx) error { _, err := newStore(tx).LockUserForDeletion(t.Context(), s.staff); return err },
			func(tx pgx.Tx) error {
				var role string
				return tx.QueryRow(t.Context(), "SELECT role FROM membership WHERE support_request_id = $1 FOR UPDATE NOWAIT", s.request).Scan(&role)
			}))
		assert.Zero(t, s.members(t))
	})
}
