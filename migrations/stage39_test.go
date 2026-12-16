package migrations_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// decisionHistoryIndexes are the 00700 indexes by parent table.
var decisionHistoryIndexes = map[string]struct{ name, def string }{
	"audit_event": {"audit_event_session_deny_idx", "CREATE INDEX audit_event_session_deny_idx ON public.audit_event " +
		"USING btree (org_id, created_at DESC) WHERE (action = 'session.deny'::text)"},
	"query_event": {"query_event_org_created_idx", "CREATE INDEX query_event_org_created_idx ON public.query_event " +
		"USING btree (org_id, created_at DESC)"},
}

// partitionIndexOf counts the indexes of partition part attached to the parent index idx (0 or 1).
func partitionIndexOf(t *testing.T, pool *pgxpool.Pool, idx, part string) int {
	t.Helper()
	return count22(t, pool, `SELECT count(*) FROM pg_inherits i JOIN pg_index x ON x.indexrelid = i.inhrelid
		WHERE i.inhparent = to_regclass('`+idx+`') AND x.indrelid = to_regclass('`+part+`')`)
}

// TestMigration00700: 00700 indexes session.deny audit rows and query
// events by organization and time on the partitioned parents, so every
// monthly partition, also one created later, has them; down drops them and
// up adds them again.
func TestMigration00700(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	pr := provider22(t, pool)
	_, err := pool.Exec(ctx, `SELECT werbot_month_partitions('audit_event', now() + interval '6 months', now() + interval '6 months'),
		werbot_month_partitions('query_event', now() + interval '6 months', now() + interval '6 months')`)
	require.NoError(t, err)

	present := func(want int) {
		t.Helper()
		for table, idx := range decisionHistoryIndexes {
			parts := partitions(t, pool, table)
			require.NotEmpty(t, parts)
			def, ok := tableIndexes(t, pool, table)[idx.name]
			assert.Equal(t, want == 1, ok, "%s on the parent", idx.name)
			if want == 1 {
				assert.Equal(t, idx.def, def)
			}
			for _, part := range parts {
				assert.Equal(t, want, partitionIndexOf(t, pool, idx.name, part), "%s on %s", idx.name, part)
			}
		}
	}
	present(1)

	_, err = pr.DownTo(ctx, 682)
	require.NoError(t, err)
	present(0)

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	present(1)
}
