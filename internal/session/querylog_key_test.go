package session_test

import (
	"testing"

	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
)

// TestQuerylogReadsEncrypted: querylog.ingest writes the same rows from a sealed
// recording and from a plain one that v1.2.0 began, also for a line that goes
// on in the next chunk.
func TestQuerylogReadsEncrypted(t *testing.T) {
	for kind, enc := range map[string]int{"plain": 0, "sealed": 1} {
		t.Run(kind, func(t *testing.T) {
			e := newIngestEnv(t)
			if enc == 0 { // as Begin of v1.2.0 leaves it
				_, err := e.sys.Exec(t.Context(), "UPDATE recording SET enc_version = 0, enc_key = NULL")
				require.NoError(t, err)
			}
			stream := queryLine(1, "SELECT 1") + queryLine(2, "SELECT 2")
			for _, raw := range []string{stream[:len(stream)-10], stream[len(stream)-10:]} {
				e.chunk(t, raw)
			}
			obj, err := e.object(t, 0)
			require.NoError(t, err)
			assert.Equal(t, enc == 0, string(obj[:2]) == "\x1f\x8b", "a gzip header")
			e.start(t)
			e.waitJob(t, 0, "completed")
			e.waitJob(t, 1, "completed")
			assert.Equal(t, []string{"SELECT 1", "SELECT 2"}, e.texts(t))
		})
	}
}

// TestQuerylogIngestLostKey: without the key of the organization the job fails
// and is repeated; it writes nothing and gives nothing up. With the key back it
// writes the rows.
func TestQuerylogIngestLostKey(t *testing.T) {
	e := newIngestEnv(t)
	e.chunk(t, session.QuerylogSample)
	restore := e.breakKey(t, badKeys["lost"])
	e.keys.ForgetAll()
	e.start(t)
	id := e.waitJob(t, 0, string(rivertype.JobStateRetryable))
	assert.Zero(t, e.count(t, "SELECT count(*) FROM query_event"))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM river_job WHERE errors[1]->>'error' = 'the encryption key of the organization cannot be read; ask the operator'"))
	restore()
	_, err := e.client.JobRetry(t.Context(), id)
	require.NoError(t, err)
	e.waitJob(t, 0, "completed")
	assert.Equal(t, 4, e.count(t, "SELECT count(*) FROM query_event"))
}

// TestQuerylogIngestDamagedChunk: the job of a chunk that does not open fails
// and is repeated: it writes no row and is not completed. With the chunk back it
// writes the rows.
func TestQuerylogIngestDamagedChunk(t *testing.T) {
	e := newIngestEnv(t)
	e.chunk(t, session.QuerylogSample)
	stored := e.body(t, e.store, 0)
	put := func(obj string) {
		_, err := e.store.Put(t.Context(), e.f.OrgID, e.sid, 0, []byte(obj))
		require.NoError(t, err)
	}
	put(stored[:len(stored)-1])
	e.start(t)
	id := e.waitJob(t, 0, string(rivertype.JobStateRetryable))
	assert.Zero(t, e.count(t, "SELECT count(*) FROM query_event"))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM river_job WHERE errors[1]->>'error' LIKE '%chunk does not open'"))
	put(stored)
	_, err := e.client.JobRetry(t.Context(), id)
	require.NoError(t, err)
	e.waitJob(t, 0, "completed")
	assert.Equal(t, 4, e.count(t, "SELECT count(*) FROM query_event"))
}

// TestQuerylogIngestReplacedKey: a new key in place of the lost one is named as
// the reason, not a damaged chunk.
func TestQuerylogIngestReplacedKey(t *testing.T) {
	e := newIngestEnv(t)
	e.chunk(t, session.QuerylogSample)
	e.replaceKey(t)
	e.keys.ForgetAll()
	e.start(t)
	e.waitJob(t, 0, string(rivertype.JobStateRetryable))
	assert.Zero(t, e.count(t, "SELECT count(*) FROM query_event"))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM river_job WHERE errors[1]->>'error' = 'the encryption key of the organization cannot be read; ask the operator'"))
}
