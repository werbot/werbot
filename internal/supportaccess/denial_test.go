package supportaccess

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// denied is a new request of user that the owner denies.
func (s *stand) denied(t *testing.T, user uuid.UUID) Request {
	t.Helper()
	r, err := s.create(s.ask(by(user)))
	require.NoError(t, err)
	_, err = s.svc.Deny(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
	require.NoError(t, err)
	return r
}

// TestEmergencyAfterDenial: a denial by an owner closes the emergency access of the
// organization to everybody for 24 hours from the last one. A normal request and its
// start go on, and so does an access that runs.
func TestEmergencyAfterDenial(t *testing.T) {
	s := newStand(t)
	other, third := s.newStaff(t, "Olaf"), s.newStaff(t, "Nora")
	running, err := s.create(s.ask(by(third)))
	require.NoError(t, err)
	require.NoError(t, s.grant(running))
	first, last := s.denied(t, s.staff), s.denied(t, s.staff)
	refused := func(user uuid.UUID, by Request) {
		t.Helper()
		before := s.all(t)
		_, err := s.create(s.ask(func(in *NewRequest) { in.RequestedBy = user }, emergency))
		require.ErrorIs(t, err, ErrEmergencyDenied)
		assert.EqualError(t, err, "possible again at "+s.nextEmergency(t, "decided_at", by.ID)+
			": support access was denied in the last 24 hours: failed precondition")
		assert.Equal(t, before, s.all(t))
	}
	refused(s.staff, last)
	refused(other, last)
	ago := func(r Request, since string) {
		s.exec(t, "UPDATE support_access_request SET decided_at = now() - $2::text::interval WHERE id = $1", r.ID, since)
	}
	ago(first, "25 hours")
	ago(last, "23 hours 59 minutes")
	refused(other, last)
	ago(first, "1 hour")
	refused(other, first)

	c := dbtest.NewTenant(t, s.pool, "c")
	_, err = s.create(s.ask(emergency, func(in *NewRequest) { in.OrgID = c.ID }))
	require.NoError(t, err, "another organization")
	normal, err := s.create(s.ask())
	require.NoError(t, err, "a normal request")
	require.NoError(t, s.grant(normal), "an owner has approved it")
	assert.Equal(t, 1, one[int](t, s, "SELECT count(*) FROM membership WHERE support_request_id = $1", running.ID), "it runs on")

	ago(first, "24 hours")
	ago(last, "24 hours")
	_, err = s.create(s.ask(by(other), emergency))
	require.NoError(t, err)
}

// TestDenialOutlivesPeople: a denial counts whatever becomes of the person who asked
// and of the owner who gave it.
func TestDenialOutlivesPeople(t *testing.T) {
	remove := func(s *stand, user uuid.UUID) error {
		address := s.emailOf(t, user)
		return s.system(func(tx pgx.Tx) error { _, err := s.ids.DeleteUser(t.Context(), tx, address); return err })
	}
	for name, change := range map[string]func(*stand) error{
		"requester deleted": func(s *stand) error { return remove(s, s.staff) },
		"owner deleted":     func(s *stand) error { return remove(s, s.a.Owner) },
		"owner demoted": func(s *stand) error {
			return s.ids.UpdateMemberRole(principal.With(t.Context(), owner(s.a.ID, s.second)), s.a.Owner, principal.RoleMember)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			other := s.newStaff(t, "Olaf")
			s.denied(t, s.staff)
			require.NoError(t, change(s))
			_, err := s.create(s.ask(by(other), emergency))
			require.ErrorIs(t, err, ErrEmergencyDenied)
		})
	}
}

// TestEmergencyAfterOtherEnds: only a denial by somebody of the organization closes
// the emergency access.
func TestEmergencyAfterOtherEnds(t *testing.T) {
	for name, set := range map[string]string{
		"expired":                "status = 'expired', expires_at = now()",
		"ended":                  "status = 'ended', started_at = now(), expires_at = now(), decided_at = now(), decided_by = $2",
		"revoked":                "status = 'revoked', started_at = now(), expires_at = now(), decided_at = now(), decided_by = $2",
		"denied without anybody": "status = 'denied', expires_at = now(), decided_at = now()",
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			r, err := s.create(s.ask())
			require.NoError(t, err)
			s.exec(t, "UPDATE support_access_request SET "+set+" WHERE id = $1 AND $2::uuid IS NOT NULL", r.ID, s.a.Owner)
			_, err = s.create(s.ask(emergency))
			assert.NoError(t, err)
		})
	}
}

// TestLongestBlockWins: of an emergency access and a denial the later one says when
// the next emergency access is possible.
func TestLongestBlockWins(t *testing.T) {
	s := newStand(t)
	other := s.newStaff(t, "Olaf")
	used, err := s.create(s.ask(emergency))
	require.NoError(t, err)
	third := s.newStaff(t, "Nora")
	denied := s.denied(t, other)
	try := func() error { _, err := s.create(s.ask(by(third), emergency)); return err }
	assert.ErrorIs(t, try(), ErrEmergencyDenied)
	s.exec(t, "UPDATE support_access_request SET decided_at = now() - interval '2 hours' WHERE id = $1", denied.ID)
	err = try()
	assert.ErrorIs(t, err, ErrEmergencyUsed)
	assert.ErrorContains(t, err, s.nextEmergency(t, "started_at", used.ID))
}

// TestDenialMeetsEmergency: a denial and an emergency access of another person at the
// same moment pass one after the other. After the denial no access opens; an access
// that was first stays.
func TestDenialMeetsEmergency(t *testing.T) {
	for _, denialFirst := range []bool{true, false} {
		s := newStand(t)
		other, r := s.newStaff(t, "Olaf"), s.waiting(t)
		deny := func() error {
			_, err := s.svc.Deny(context.Background(), owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}
		start := func(tx pgx.Tx) error {
			_, err := s.svc.Create(context.Background(), tx, s.ask(by(other), emergency))
			return err
		}
		if denialFirst {
			gate, err := s.sys.Begin(t.Context())
			require.NoError(t, err)
			defer gate.Rollback(context.Background()) //nolint:errcheck // done on success
			_, err = gate.Exec(t.Context(), "SELECT FROM support_access_request WHERE id = $1 FOR UPDATE", r.ID)
			require.NoError(t, err)
			denied := s.started(t, deny) // it has every lock but that of the request
			require.Empty(t, denied)
			started := make(chan error, 1)
			go func() { started <- s.system(start) }()
			s.waiters(t, 2)
			require.NoError(t, gate.Rollback(t.Context()))
			require.NoError(t, <-denied)
			require.ErrorIs(t, <-started, ErrEmergencyDenied)
		} else {
			var denied <-chan error
			require.NoError(t, s.system(func(tx pgx.Tx) error {
				err := start(tx)
				denied = s.started(t, deny)
				assert.Empty(t, denied, "the denial waits")
				return err
			}))
			require.NoError(t, <-denied)
		}
		assert.Equal(t, !denialFirst, one[bool](t, s, "SELECT EXISTS (SELECT FROM membership WHERE org_id = $1 AND user_id = $2)", s.a.ID, other))
		assert.Equal(t, "denied", s.now(t, r.ID).Status)
	}
}

// TestEmergencyBlockUsesIndexes: the requests of an organization are never deleted, so
// the question about the last 24 hours must not read them all.
func TestEmergencyBlockUsesIndexes(t *testing.T) {
	s := newStand(t)
	s.exec(t, `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, emergency,
			status, decided_by, decided_at, started_at, expires_at, created_at, msp_name)
		SELECT $1, $2, 'x', '', 'A session does not start', 'admin', '1 hour', n % 2 = 0, CASE n % 2 WHEN 0 THEN 'ended' ELSE 'denied' END,
			$3, at, CASE n % 2 WHEN 0 THEN at END, at, at, CASE n % 2 WHEN 0 THEN '' ELSE 'MSP' END
		FROM (SELECT n, now() - interval '2 days' - n * interval '1 minute' AS at FROM generate_series(1, 20000) AS n) AS old`, s.a.ID, s.staff, s.a.Owner)
	_, err := dbtest.OwnerPool(t, s.pool).Exec(t.Context(), "ANALYZE support_access_request")
	require.NoError(t, err)
	require.NoError(t, s.system(func(tx pgx.Tx) error {
		read := func(query func() error) int64 { // rows and index entries
			var before, after int64
			sum := func(n *int64) {
				require.NoError(t, tx.QueryRow(t.Context(), `SELECT pg_stat_get_xact_tuples_returned(c.oid) + (SELECT sum(pg_stat_get_xact_tuples_returned(i.indexrelid))
					FROM pg_index i WHERE i.indrelid = c.oid) FROM pg_class c WHERE c.oid = 'support_access_request'::regclass`).Scan(n))
			}
			sum(&before)
			require.NoError(t, query())
			sum(&after)
			return after - before
		}
		assert.Less(t, read(func() error {
			_, err := dbq.New(tx).EmergencyBlock(t.Context(), s.a.ID)
			assert.ErrorIs(t, err, pgx.ErrNoRows)
			return nil
		}), int64(10), "of 20000 requests")
		assert.Less(t, read(func() error {
			refused, err := dbq.New(tx).MSPRefused(t.Context(), dbq.MSPRefusedParams{OrgID: s.a.ID, WithinSecs: MSPApprovalAfter.Seconds()})
			assert.False(t, refused)
			return err
		}), int64(10), "of 20000 requests")
		assert.GreaterOrEqual(t, read(func() error {
			_, err := tx.Exec(t.Context(), "SELECT count(*) FROM support_access_request WHERE reason <> ''")
			return err
		}), int64(20000), "control")
		return nil
	}))
}
