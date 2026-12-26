package orglife

import (
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk/recordings"
)

// asOwner runs sql as the owner of the tables, as the migrations of a module do.
func (r *rig) asOwner(t *testing.T, sql string) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, r.pool).Exec(t.Context(), sql)
	require.NoError(t, err, sql)
}

// holdsTable adds a table of the form that the module worm gives it; werbot-ee tests
// with that of its migrations.
func (r *rig) holdsTable(t *testing.T) {
	t.Helper()
	r.asOwner(t, `CREATE TABLE ee_legal_hold (org_id uuid NOT NULL REFERENCES organization ON DELETE CASCADE, released_at timestamptz);
		SELECT werbot_org_rls('ee_legal_hold')`)
}

func (r *rig) hold(t *testing.T, org uuid.UUID) {
	t.Helper()
	r.exec(t, "INSERT INTO ee_legal_hold (org_id) VALUES ($1)", org)
}

func (r *rig) release(t *testing.T, org uuid.UUID) {
	t.Helper()
	r.exec(t, "UPDATE ee_legal_hold SET released_at = now() WHERE org_id = $1", org)
}

// unreadableHolds make the table of the holds one that the core cannot read, and back.
var unreadableHolds = map[string][2]string{
	"no right":                   {"REVOKE SELECT ON ee_legal_hold FROM werbot_system", "GRANT SELECT ON ee_legal_hold TO werbot_system"},
	"columns of another version": {"ALTER TABLE ee_legal_hold RENAME released_at TO ended_at", "ALTER TABLE ee_legal_hold RENAME ended_at TO released_at"},
}

// TestDeleteBlockedByHoldInDatabase: a legal hold in the table of the module refuses the
// deletion of its organization where no module answers for it. A released hold and one of
// B do not. Without the table nothing is held; a table that cannot be read refuses, and
// the log names it with its schema.
func TestDeleteBlockedByHoldInDatabase(t *testing.T) {
	r := newLifeRig(t)
	r.deletes(t, month, "no table")
	r.holdsTable(t)
	r.hold(t, r.b.ID)
	r.hold(t, r.a.ID)
	r.refused(t, refusedHeld, "a hold of A")
	assert.Zero(t, r.looks, "the module is not needed for this")
	r.release(t, r.a.ID)
	r.deletes(t, month, "control: released, and one of B")

	for name, sql := range unreadableHolds {
		r.asOwner(t, sql[0])
		r.refused(t, refusedUnread, name)
		r.asOwner(t, sql[1])
		r.deletes(t, month, "control: "+name)
	}
	assert.Contains(t, r.log.String(), "legal holds in the table public.ee_legal_hold: ")
}

// TestDeleteBlockedByEitherAnswer: the table and the module can differ. A hold that one of
// them has refuses, and so does an error of one of them.
func TestDeleteBlockedByEitherAnswer(t *testing.T) {
	r := newLifeRig(t)
	r.holdsTable(t)
	r.hold(t, r.a.ID)
	r.holds = func(int) ([]recordings.Window, error) { return nil, nil }
	r.refused(t, refusedHeld, "only the table has it")
	r.release(t, r.a.ID)
	r.holds = func(int) ([]recordings.Window, error) { return []recordings.Window{{OrgID: r.a.ID}}, nil }
	r.refused(t, refusedHeld, "only the module has it")
	r.holds = func(int) ([]recordings.Window, error) { return nil, errors.New("broken") }
	r.refused(t, refusedUnread, "the module does not know")
	r.holds = nil
	r.deletes(t, month, "control: neither")
	// set between the two looks, the second of which has A locked
	r.holds = func(look int) ([]recordings.Window, error) {
		if look == 1 {
			r.hold(t, r.a.ID)
		}
		return nil, nil
	}
	r.refused(t, refusedHeld, "set after the first look")
}

// TestPurgeBlockedByHoldInDatabase: a legal hold in the table of the module stops the purge
// before its begin and before each step, whatever the module answers, and so does a table
// that cannot be read. B has a hold all the time. After the release the rest follows.
func TestPurgeBlockedByHoldInDatabase(t *testing.T) {
	t.Parallel()
	last := 2 + len((&purgeRun{Purger: &Purger{}}).steps()) // the look before the last step
	for look := range last + 1 {
		if look == 2 {
			continue // A is locked then, and nobody can add a hold
		}
		t.Run(fmt.Sprint("after look ", look), func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			r.holdsTable(t)
			r.hold(t, r.b.ID)
			before, others := r.rig.named(t, r.a.ID), r.others(t)
			held := func() { r.hold(t, r.a.ID) }
			if look == 0 {
				held()
			}
			r.holds = func(n int) ([]recordings.Window, error) {
				if n == look {
					held()
				}
				return nil, nil
			}
			require.False(t, r.run(t))
			require.False(t, r.gone(t))
			assert.Equal(t, look, r.looks, "the next one finds it")
			assert.Equal(t, []string{blocked + "legal_hold"}, r.events(t))
			assert.Equal(t, 24, r.left(t))
			assert.Contains(t, r.log.String(), "release it in the Enterprise edition first, an expired license is enough")
			if look < 2 {
				before["ee_legal_hold"] = 1
				r.requireUntouched(t, before, "held before the begin")
			}
			assert.Equal(t, look < 4, r.ofA() == 6, "objects")
			r.holds = nil
			r.release(t, r.a.ID)
			r.later(t, day)
			require.False(t, r.run(t))
			r.requirePurged(t)
			assert.Equal(t, others, r.others(t))
		})
	}
	for name, sql := range unreadableHolds {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			r.holdsTable(t)
			before := r.rig.named(t, r.a.ID)
			r.asOwner(t, sql[0])
			require.False(t, r.run(t))
			assert.Equal(t, []string{blocked + "legal_holds_unreadable"}, r.events(t))
			assert.Contains(t, r.log.String(), "legal holds in the table public.ee_legal_hold: ")
			r.asOwner(t, sql[1])
			r.requireUntouched(t, before, name)
			require.False(t, r.run(t))
			r.requirePurged(t)
		})
	}
}

// oneConnection is a pool like that of r with a single connection: others have the rest.
func (r *rig) oneConnection(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg := r.pool.Config()
	cfg.MaxConns = 1
	return poolOf(t, cfg)
}

// TestHoldsUnderLockTakeNoConnection: with the organization locked, the table is asked over
// the connection that has the lock. A deletion and a purge get through with one alone.
func TestHoldsUnderLockTakeNoConnection(t *testing.T) {
	t.Run("deletion", func(t *testing.T) {
		r := newLifeRig(t)
		r.life.pool = r.oneConnection(t)
		r.holdsTable(t)
		r.hold(t, r.b.ID)
		r.deletes(t, month, "nothing is held")
		r.holds = func(look int) ([]recordings.Window, error) {
			if look == 1 {
				r.hold(t, r.a.ID)
			}
			return nil, nil
		}
		r.refused(t, refusedHeld, "set after the first look")
	})
	t.Run("purge", func(t *testing.T) {
		r := newPurgerRig(t)
		r.purger.pool = r.oneConnection(t)
		r.holdsTable(t)
		r.hold(t, r.b.ID)
		others := r.others(t)
		require.False(t, r.run(t))
		r.requirePurged(t)
		assert.Equal(t, others, r.others(t))
	})
}
