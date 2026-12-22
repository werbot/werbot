package session_test

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

// hangingBucket takes chunks and does not give them back until release.
type hangingBucket struct {
	recstore.Bucket
	asked   chan struct{}
	release chan struct{}
}

func (b hangingBucket) Get(ctx context.Context, org, sid uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	b.asked <- struct{}{}
	<-b.release
	return b.Bucket.Get(ctx, org, sid, seq, version)
}

// queues are the queues of the querylog.ingest jobs of e and how many each has.
func (e *ingestEnv) queues(t *testing.T) (got map[string]int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT jsonb_object_agg(queue, n) FROM (SELECT queue, count(*) n FROM river_job
		WHERE kind = 'querylog.ingest' AND args->>'org_id' = $1 GROUP BY queue) q`, e.f.OrgID.String()).Scan(&got))
	return got
}

// events counts the query events of e's organization.
func (e *ingestEnv) events(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM query_event WHERE org_id = $1", e.f.OrgID).Scan(&n))
	return n
}

func (e *ingestEnv) waitEvents(t *testing.T, want int, otherwise string) {
	t.Helper()
	require.Eventually(t, func() bool { return e.events(t) == want }, 15*time.Second, 20*time.Millisecond, otherwise)
}

// TestQuerylogOwnBucketQueue: the query logs of recordings in an own bucket
// have a queue of their own, so a bucket that does not give chunks back holds up
// neither those of an organization in the storage of the installation nor the
// audit export. A job that an older server queued in export is worked there.
func TestQuerylogOwnBucketQueue(t *testing.T) {
	const many = 8 // more than both queues have workers
	recA, recB, p, _ := twoOrgs(t)
	bucket := hangingBucket{recstore.NewFS(t.TempDir()), make(chan struct{}, many), make(chan struct{})}
	p.own[recA.f.OrgID] = ownBucket{bucket, bucketA}
	workers, logger := river.NewWorkers(), slog.New(slog.DiscardHandler)
	client, err := jobs.NewClient(recA.pool, workers, session.RegisterRecordingJobs(workers, recA.pool, p, recA.keys, nil, nil, nil, logger), logger)
	require.NoError(t, err)
	logOf := func(e recEnv) *ingestEnv {
		e.rec = session.NewRecordings(e.pool, p, e.keys, e.signer, client, nil)
		e.asStream(t, "mysql")
		require.NoError(t, e.begin(t))
		return &ingestEnv{recEnv: e, client: client, last: hashchain.Genesis()}
	}
	a, b := logOf(recA), logOf(recB)
	for range many {
		a.chunk(t, session.QuerylogSample)
	}
	b.chunk(t, session.QuerylogSample)
	assert.Equal(t, map[string]int{jobs.QueueQuerylogOwn: many}, a.queues(t))
	assert.Equal(t, map[string]int{jobs.QueueExport: 1}, b.queues(t))

	a.exec(t, "UPDATE river_job SET queue = 'export' WHERE queue = $1 AND (args->>'chunk')::int = 0", jobs.QueueQuerylogOwn)
	a.start(t)
	release := sync.OnceFunc(func() { close(bucket.release) })
	t.Cleanup(release) // before the client stops
	<-bucket.asked
	b.waitEvents(t, 4, "the bucket of A holds up the query log of B")
	assert.Zero(t, a.events(t))
	release()
	a.waitEvents(t, many*4, "a job of A is left, in the old or the new queue")
}
