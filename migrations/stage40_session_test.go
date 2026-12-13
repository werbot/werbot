package migrations_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// sessionEventsIndex is the 00721 index of query_event.
const sessionEventsIndex = "query_event_org_session_idx"

// TestMigration00721: 00721 indexes query events by organization, session
// and time on the partitioned parent, so every monthly partition, also one
// created later, has it; down drops it and up adds it again.
func TestMigration00721(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	pr := provider22(t, pool)
	_, err := pool.Exec(ctx, `SELECT werbot_month_partitions('query_event', now() + interval '6 months', now() + interval '6 months')`)
	require.NoError(t, err)

	present := func(want int) {
		t.Helper()
		parts := partitions(t, pool, "query_event")
		require.NotEmpty(t, parts)
		def, ok := tableIndexes(t, pool, "query_event")[sessionEventsIndex]
		assert.Equal(t, want == 1, ok, "on the parent")
		if want == 1 {
			assert.Equal(t, "CREATE INDEX query_event_org_session_idx ON public.query_event USING btree (org_id, session_id, t)", def)
		}
		for _, part := range parts {
			assert.Equal(t, want, partitionIndexOf(t, pool, sessionEventsIndex, part), "on %s", part)
		}
	}
	present(1)

	_, err = pr.DownTo(ctx, 720)
	require.NoError(t, err)
	present(0)

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	present(1)
}
