package session_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session"
)

// TestQuerylogIngestUnderRLS: the ingest job writes the chunk's query
// events in its organization's transaction, where that organization reads
// them; the job of another organization for the same chunk writes nothing.
func TestQuerylogIngestUnderRLS(t *testing.T) {
	e := newIngestEnv(t)
	other := dbtest.Seed(t, e.pool)
	e.chunk(t, session.QuerylogSample)
	_, err := e.client.Insert(t.Context(), session.QuerylogIngestArgs{Org: other.OrgID, SessionID: e.sid, Chunk: 0}, nil)
	require.NoError(t, err)
	e.start(t)
	require.Eventually(t, func() bool {
		return e.count(t, "SELECT count(*) FROM river_job WHERE kind = 'querylog.ingest' AND state = 'completed'") == 2
	}, 15*time.Second, 20*time.Millisecond, "both jobs complete")

	assert.Equal(t, 4, e.count(t, "SELECT count(*) FROM query_event"), "one row per line, none from the other organization's job")
	var own int
	require.NoError(t, dbx.InOrg(t.Context(), e.pool, e.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), "SELECT count(*) FROM query_event WHERE org_id = $1 AND session_id = $2",
			e.f.OrgID, e.sid).Scan(&own)
	}))
	assert.Equal(t, 4, own, "the organization reads its query events")
}
