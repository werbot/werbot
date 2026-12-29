package modules

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

// TestModuleJobInsertRequiresOrg: a module inserts a job whose JSON args have
// no non-nil org_id only for its periodic kinds, which run as system kinds.
func TestModuleJobInsertRequiresOrg(t *testing.T) {
	e := startBG(t, unlicense)
	insert := func(kind string, args any) error {
		return pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
			return e.jobs.Insert(t.Context(), tx, kind, args, sdk.InsertOpts{})
		})
	}
	rows := func() (n int) {
		require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM river_job WHERE kind = 'bg.work'").Scan(&n))
		return n
	}
	require.NoError(t, insert("bg.work", map[string]any{"n": 1, "org_id": uuid.New()}), "control: args with org_id")
	require.Equal(t, 1, rows())

	for _, args := range []any{nil, map[string]int{"n": 1}, map[string]any{"org_id": uuid.Nil}, map[string]any{"org_id": nil}} {
		assert.EqualError(t, insert("bg.work", args), "sdk: job args without org", "%v", args)
	}
	assert.Equal(t, 1, rows(), "no job without an organization")

	assert.NoError(t, insert("bg.tick", nil), "a periodic kind needs no organization")
	assert.Equal(t, map[string]bool{"bg.tick": true}, e.host.SystemJobKinds())
}

// TestJobPriority: Jobs.Insert passes a priority of 1 to 4 on to the queue,
// where 0 is 1; another number inserts nothing.
func TestJobPriority(t *testing.T) {
	e := startBG(t, unlicense)
	insert := func(priority int) error {
		return pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
			return e.jobs.Insert(t.Context(), tx, "bg.work", map[string]any{"org_id": uuid.New()}, sdk.InsertOpts{Priority: priority})
		})
	}
	priorities := func() []int {
		rows, err := e.sys.Query(t.Context(), "SELECT priority FROM river_job WHERE kind = 'bg.work' ORDER BY id")
		require.NoError(t, err)
		out, err := pgx.CollectRows(rows, pgx.RowTo[int])
		require.NoError(t, err)
		return out
	}
	for _, p := range []int{0, 1, 2, 3, 4} {
		require.NoError(t, insert(p), "%d", p)
	}
	require.Equal(t, []int{1, 1, 2, 3, 4}, priorities())

	for _, p := range []int{-1, 5} {
		assert.EqualError(t, insert(p), "sdk: job priority must be 0 to 4", "%d", p)
	}
	assert.Len(t, priorities(), 5, "nothing is inserted")
}

// TestJobPriorityOrder: a job that comes later with a higher priority runs
// before the ones that wait on the module queue.
func TestJobPriorityOrder(t *testing.T) {
	e := startBG(t, unlicense)
	for _, p := range []int{2, 2, 2, 2, 2, 2, 0} {
		require.NoError(t, pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
			return e.jobs.Insert(t.Context(), tx, "bg.work", map[string]any{"org_id": uuid.New()}, sdk.InsertOpts{Priority: p})
		}))
	}
	e.set(granted)
	e.host.Apply(t.Context())
	require.Eventually(t, func() bool { return e.p.works.Load() == 7 }, 10*time.Second, 20*time.Millisecond)
	var before int
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT count(*) FROM river_job WHERE kind = 'bg.work'
		AND attempted_at < (SELECT attempted_at FROM river_job WHERE kind = 'bg.work' ORDER BY id DESC LIMIT 1)`).Scan(&before))
	assert.Zero(t, before, "the last job came first")
}

// TestEnqueueChannelsCarriesOrg: notify.channel jobs carry the organization
// of the notification as org_id, with an approval or without one.
func TestEnqueueChannelsCarriesOrg(t *testing.T) {
	e := startChannels(t, chatops)
	e.enqueue(t, e.host, e.notification())
	n := e.notification()
	n.Approval = nil
	e.enqueue(t, e.host, n)
	rows, err := e.sys.Query(t.Context(), "SELECT args->>'org_id' FROM river_job WHERE kind = 'notify.channel'")
	require.NoError(t, err)
	orgs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.Equal(t, []string{e.f.OrgID.String(), e.f.OrgID.String()}, orgs)
}
