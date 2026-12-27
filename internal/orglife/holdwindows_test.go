package orglife

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/recordings"
)

// TestHoldWindows: the ranges of the active holds of every organization, none without
// the table, and an error when it is not the one that the module makes.
func TestHoldWindows(t *testing.T) {
	r := newRig(t)
	windows := func() (out []recordings.Window, err error) {
		err = r.system(t, func(tx pgx.Tx) (err error) {
			out, err = HoldWindows(t.Context(), tx)
			return err
		})
		return out, err
	}
	got, err := windows()
	require.NoError(t, err, "no table")
	assert.Empty(t, got)

	r.holdsTable(t)
	r.asOwner(t, "ALTER TABLE ee_legal_hold ADD from_ts timestamptz NOT NULL, ADD to_ts timestamptz NOT NULL")
	from := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	want := []recordings.Window{{OrgID: r.a.ID, From: from, To: from.AddDate(0, 1, 0)}, {OrgID: r.b.ID, From: from.AddDate(1, 0, 0), To: from.AddDate(2, 0, 0)}}
	for _, w := range want {
		r.exec(t, "INSERT INTO ee_legal_hold (org_id, from_ts, to_ts) VALUES ($1, $2, $3)", w.OrgID, w.From, w.To)
	}
	r.exec(t, "INSERT INTO ee_legal_hold (org_id, from_ts, to_ts, released_at) VALUES ($1, $2, now(), now())", r.a.ID, from)
	got, err = windows()
	require.NoError(t, err)
	for i := range got {
		got[i].From, got[i].To = got[i].From.UTC(), got[i].To.UTC()
	}
	assert.ElementsMatch(t, want, got, "a released one is none")

	broken := map[string][2]string{"no to_ts": {"ALTER TABLE ee_legal_hold RENAME to_ts TO until", "ALTER TABLE ee_legal_hold RENAME until TO to_ts"}}
	for name, sql := range unreadableHolds {
		broken[name] = sql
	}
	for name, sql := range broken {
		r.asOwner(t, sql[0])
		got, err = windows()
		require.ErrorContains(t, err, "legal holds in the table public.ee_legal_hold: ", name)
		assert.Empty(t, got, name)
		r.asOwner(t, sql[1])
		got, err = windows()
		require.NoError(t, err, "control: %s", name)
		assert.Len(t, got, 2)
	}
}

// TestLockHoldWindows: the ranges are those of HoldWindows, nobody changes a hold of A or
// B until the transaction ends, and while somebody does it is an error at once.
func TestLockHoldWindows(t *testing.T) {
	r := newRig(t)
	lock := func(then func()) (out []recordings.Window, err error) {
		err = r.system(t, func(tx pgx.Tx) (err error) {
			if out, err = LockHoldWindows(t.Context(), tx); err == nil {
				then()
			}
			return err
		})
		return out, err
	}
	got, err := lock(func() {})
	require.NoError(t, err, "no table")
	assert.Empty(t, got)

	r.holdsTable(t)
	r.asOwner(t, "ALTER TABLE ee_legal_hold ADD from_ts timestamptz NOT NULL DEFAULT now(), ADD to_ts timestamptz NOT NULL DEFAULT now()")
	r.exec(t, "INSERT INTO ee_legal_hold (org_id) VALUES ($1), ($2)", r.a.ID, r.b.ID)
	for _, sql := range []string{"INSERT INTO ee_legal_hold (org_id) SELECT org_id FROM ee_legal_hold LIMIT 1", "UPDATE ee_legal_hold SET to_ts = to_ts + interval '1 day'",
		"UPDATE ee_legal_hold SET released_at = now()"} {
		change := func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "SET LOCAL lock_timeout = '200ms'")
			if err == nil {
				_, err = tx.Exec(t.Context(), sql)
			}
			return err
		}
		_, err = lock(func() { require.ErrorContains(t, r.system(t, change), "55P03", sql) })
		require.NoError(t, err)
		require.NoError(t, r.system(t, func(tx pgx.Tx) error {
			require.NoError(t, change(tx), "control: %s", sql)
			_, err := lock(func() { t.Error("locked") })
			require.ErrorContains(t, err, "55P03", sql)
			return nil
		}))
	}
	got, err = lock(func() {})
	require.NoError(t, err)
	assert.Empty(t, got, "all released")
}

// TestHoldsOf: the value for A changes with every change of its active holds, also when
// the window stays the same, and with none of B. With the lock it is as TestLockHoldWindows.
func TestHoldsOf(t *testing.T) {
	r := newRig(t)
	of := func(lock bool) (holds string, err error) {
		err = r.system(t, func(tx pgx.Tx) (err error) {
			holds, err = HoldsOf(t.Context(), tx, r.a.ID, lock)
			return err
		})
		return holds, err
	}
	none, err := of(true)
	require.NoError(t, err, "no table")
	assert.Empty(t, none)

	r.holdsTable(t)
	r.asOwner(t, "ALTER TABLE ee_legal_hold ADD user_ids uuid[] NOT NULL DEFAULT '{}', ADD id uuid NOT NULL DEFAULT uuidv7()")
	seen := map[string]string{}
	for _, step := range []struct {
		sql     string
		changes bool
	}{
		{"INSERT INTO ee_legal_hold (org_id) VALUES ($1)", true},
		{"INSERT INTO ee_legal_hold (org_id) VALUES ($1)", true},
		{"UPDATE ee_legal_hold SET user_ids = ARRAY[uuidv7()] WHERE org_id = $1", true},
		{"INSERT INTO ee_legal_hold (org_id, released_at) VALUES ($1, now())", false},
		{"UPDATE ee_legal_hold SET released_at = now() WHERE id = (SELECT min(id::text)::uuid FROM ee_legal_hold WHERE org_id = $1)", true},
	} {
		last, err := of(false)
		require.NoError(t, err)
		seen[last] = step.sql
		r.exec(t, step.sql, r.b.ID)
		now, err := of(true)
		require.NoError(t, err)
		assert.Equal(t, last, now, "of B: %s", step.sql)
		r.exec(t, step.sql, r.a.ID)
		now, err = of(true)
		require.NoError(t, err)
		if !step.changes {
			assert.Equal(t, last, now, step.sql)
			continue
		}
		assert.NotContains(t, seen, now, step.sql)
	}
	r.release(t, r.a.ID)
	now, err := of(false)
	require.NoError(t, err)
	assert.Empty(t, now, "all of A are released")

	require.NoError(t, r.system(t, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "UPDATE ee_legal_hold SET released_at = NULL")
		require.NoError(t, err)
		_, err = of(true)
		require.ErrorContains(t, err, "55P03")
		_, err = of(false)
		require.NoError(t, err)
		return nil
	}))
	for name, sql := range unreadableHolds {
		r.asOwner(t, sql[0])
		_, err = of(false)
		require.ErrorContains(t, err, "legal holds in the table public.ee_legal_hold: ", name)
		r.asOwner(t, sql[1])
	}
}
