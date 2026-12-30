package migrations_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRiverArgsBackfill: 00762 copies the organization of every unfinished
// notify.channel job (n.OrgID) to the org_id key the worker middleware
// reads; finished jobs and other kinds keep their args, and a database
// without River's tables migrates.
func TestRiverArgsBackfill(t *testing.T) {
	pool := ownerDB(t)
	ctx := t.Context()
	p := provider22(t, pool)
	_, err := p.DownTo(ctx, 761) // 00762: no data change
	require.NoError(t, err)

	a, b := uuid.New(), uuid.New()
	notify := func(org string) string {
		return `{"channel":"slack","n":{"OrgID":` + org + `,"Kind":"approval"},"step":0}`
	}
	insert := func(kind, args, state string) (id int64) {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO river_job (kind, args, state, max_attempts, finalized_at)
			VALUES ($1, $2, $3::text::river_job_state, 10, CASE WHEN $3::text IN ('completed', 'cancelled', 'discarded') THEN now() END) RETURNING id`,
			kind, args, state).Scan(&id))
		return id
	}
	liveA := insert("notify.channel", notify(`"`+a.String()+`"`), "available")
	liveB := insert("notify.channel", notify(`"`+b.String()+`"`), "retryable")
	noOrg := insert("notify.channel", `{"channel":"slack","n":{"Kind":"approval"}}`, "scheduled")
	finished := map[int64]string{}
	for _, st := range []string{"completed", "cancelled", "discarded"} {
		args := notify(`"` + a.String() + `"`)
		finished[insert("notify.channel", args, st)] = args
	}
	other := `{"to":"x","n":{"OrgID":"` + a.String() + `"}}`
	finished[insert("send_email", other, "available")] = other

	_, err = p.UpByOne(ctx)
	require.NoError(t, err)
	args := func(id int64) (m map[string]any) {
		var raw []byte
		require.NoError(t, pool.QueryRow(ctx, "SELECT args FROM river_job WHERE id = $1", id).Scan(&raw))
		require.NoError(t, json.Unmarshal(raw, &m))
		return m
	}
	assert.Equal(t, a.String(), args(liveA)["org_id"], "A's job runs in A")
	assert.Equal(t, b.String(), args(liveB)["org_id"], "B's job runs in B")
	got, ok := args(noOrg)["org_id"]
	assert.True(t, ok && got == nil, "a job without n.OrgID gets a null org_id and is cancelled")
	for id, want := range finished {
		var raw []byte
		require.NoError(t, pool.QueryRow(ctx, "SELECT args FROM river_job WHERE id = $1", id).Scan(&raw))
		assert.JSONEq(t, want, string(raw), "job %d untouched", id)
	}

	_, err = p.Down(ctx)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "DROP TABLE river_job")
	require.NoError(t, err)
	_, err = p.UpByOne(ctx)
	assert.NoError(t, err, "a database without river_job migrates")
}
