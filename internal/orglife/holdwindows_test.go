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
