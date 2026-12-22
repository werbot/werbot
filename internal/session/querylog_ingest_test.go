package session_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/werbot/werbot/internal/connector/mysql" // registers a querylog type
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
)

// syncBuffer is a log sink the River workers write while the test reads.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ingestEnv is a begun querylog recording of recEnv whose chunks enqueue
// querylog.ingest on client; the client works them once started.
type ingestEnv struct {
	recEnv
	client *river.Client[pgx.Tx]
	logs   *syncBuffer
	last   []byte // chain hash of the last ingested chunk
	seq    int
}

func newIngestEnv(t *testing.T) *ingestEnv {
	t.Helper()
	e := &ingestEnv{recEnv: newRecEnv(t), logs: &syncBuffer{}, last: hashchain.Genesis()}
	logger := slog.New(slog.NewTextHandler(e.logs, nil))
	workers, stores := river.NewWorkers(), session.StaticStores(e.store, "fs")
	client, err := jobs.NewClient(e.pool, workers, session.RegisterRecordingJobs(workers, e.pool, e.store, stores, e.keys, nil, nil, nil, logger), logger)
	require.NoError(t, err)
	e.client = client
	e.rec = session.NewRecordings(e.pool, stores, e.keys, e.signer, client, nil)
	e.asStream(t, "mysql")
	require.NoError(t, e.begin(t))
	return e
}

func (e *ingestEnv) start(t *testing.T) {
	t.Helper()
	require.NoError(t, e.client.Start(context.Background()))
	t.Cleanup(func() { _ = e.client.Stop(context.Background()) })
}

// chunk ingests raw as the next chunk.
func (e *ingestEnv) chunk(t *testing.T, raw string) {
	t.Helper()
	gz := gzipOf(t, []byte(raw))
	e.last = hashchain.Next(e.last, gz)
	require.NoError(t, e.ingest(t, e.seq, e.last, gz))
	e.seq++
}

// waitJob waits until the ingest job of chunk is in state and returns its id.
func (e *ingestEnv) waitJob(t *testing.T, chunk int, state string) (id int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		var got string
		err := e.sys.QueryRow(context.Background(), `SELECT id, state FROM river_job
			WHERE kind = 'querylog.ingest' AND (args->>'chunk')::int = $1`, chunk).Scan(&id, &got)
		return err == nil && got == state
	}, 15*time.Second, 20*time.Millisecond, "job of chunk %d never %s", chunk, state)
	return id
}

func (e *ingestEnv) count(t *testing.T, query string) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), query).Scan(&n))
	return n
}

// texts returns the text of every query_event row in t order.
func (e *ingestEnv) texts(t *testing.T) []string {
	t.Helper()
	rows, err := e.sys.Query(t.Context(), "SELECT text FROM query_event ORDER BY t")
	require.NoError(t, err)
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return texts
}

// jsonLine is v as one querylog line.
func jsonLine(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b) + "\n"
}

// An accepted querylog chunk enqueues querylog.ingest in its transaction; a
// repeated or refused chunk and an asciicast recording enqueue nothing.
func TestIngestChunkEnqueuesQuerylog(t *testing.T) {
	e := newIngestEnv(t)
	e.chunk(t, session.QuerylogSample)
	var kind, queue string
	var args map[string]any
	var maxAttempts int
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT kind, queue, args, max_attempts FROM river_job").
		Scan(&kind, &queue, &args, &maxAttempts))
	assert.Equal(t, [3]any{"querylog.ingest", jobs.QueueExport, math.MaxInt16}, [3]any{kind, queue, maxAttempts})
	assert.Equal(t, map[string]any{"org_id": e.f.OrgID.String(), "session_id": e.sid.String(), "chunk": float64(0)}, args)

	gz := gzipOf(t, []byte(session.QuerylogSample))
	assert.ErrorIs(t, e.ingest(t, 0, hashchain.Next(hashchain.Genesis(), gz), gz), apperr.ErrAlreadyExists)
	e.store.down.Store(true)
	assert.ErrorIs(t, e.ingest(t, 1, hashchain.Next(e.last, gz), gz), apperr.ErrUnavailable)
	e.store.down.Store(false)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM river_job"), "a repeat and a refused chunk enqueue nothing")

	cast := e.f.StartSession(t, e.pool, e.f.MemberID) // not begun: its first chunk opens an asciicast recording
	require.NoError(t, e.rec.IngestChunk(t.Context(), e.f.OrgID, e.f.InstanceID, cast, 0, hashchain.Next(hashchain.Genesis(), gz), gz))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM river_job"), "asciicast")
}

// The job writes one query_event per line with the session's organization
// and completes itself in the insert transaction.
func TestQuerylogIngest(t *testing.T) {
	e := newIngestEnv(t)
	e.chunk(t, session.QuerylogSample)
	e.start(t)
	e.waitJob(t, 0, "completed")

	type row struct {
		Kind, Text, DB   string
		Classes, Tables  []string
		Decision         string
		Rows, DurationUS int64
		Error            string
		Offset           float64
		SameOrg          bool
	}
	rows, err := e.sys.Query(t.Context(), `SELECT q.kind, q.text, q.db, q.classes, q.tables, q.decision, q.rows,
		q.duration_us, q.error, extract(epoch FROM q.t - s.started_at)::float8, q.org_id = s.org_id
		FROM query_event q JOIN session s ON s.id = q.session_id ORDER BY q.t`)
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	require.NoError(t, err)
	assert.Equal(t, []row{
		{"query", "SELECT * FROM users", "app", []string{"read"}, []string{"users"}, "allow", 3, 120, "", 1.5, true},
		{"execute", "DELETE FROM users WHERE id = $1", "", []string{"write"}, []string{"users"}, "deny", 0, 0, "denied by policy", 2, true},
		{"tool_call", `query {"sql":"SELECT 1"}`, "", []string{}, []string{}, "allow", 0, 900, "", 2.25, true},
		{"file", "open /srv/a", "", []string{}, []string{}, "", 0, 0, "", 3, true},
	}, got)
}

// text is cut to MaxQueryText bytes on a rune boundary; NUL, which Postgres
// text refuses, is dropped instead of failing the job forever.
func TestQuerylogIngestTruncates(t *testing.T) {
	e := newIngestEnv(t)
	e.chunk(t, jsonLine(t, map[string]any{"t": 1, "kind": "query", "sql": strings.Repeat("я", 5000)})+
		jsonLine(t, map[string]any{"t": 2, "kind": "tool_call", "command": "a\x00b", "error": "e\x00"}))
	e.start(t)
	e.waitJob(t, 0, "completed")
	texts := e.texts(t)
	require.Len(t, texts, 2)
	assert.LessOrEqual(t, len(texts[0]), session.MaxQueryText)
	assert.Greater(t, len(texts[0]), session.MaxQueryText-2)
	assert.True(t, utf8.ValidString(texts[0]))
	assert.Equal(t, "ab", texts[1])
}

// A failure after the rows are inserted, before COMMIT, rolls them back with
// the job's completion; River's retry inserts each line once.
func TestQuerylogIngestNoDuplicates(t *testing.T) {
	e := newIngestEnv(t)
	_, err := dbtest.OwnerPool(t, e.pool).Exec(t.Context(), `CREATE SEQUENCE fail_once;
		CREATE FUNCTION fail_once() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF nextval('fail_once') = 1 THEN RAISE EXCEPTION 'injected failure before commit'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER fail_once BEFORE UPDATE ON river_job FOR EACH ROW WHEN (NEW.state = 'completed') EXECUTE FUNCTION fail_once()`)
	require.NoError(t, err)
	e.chunk(t, session.QuerylogSample)
	e.start(t)
	e.waitJob(t, 0, "completed")
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM river_job, jsonb_array_elements(to_jsonb(errors)) err
		WHERE err->>'error' LIKE '%injected failure before commit%'`), "the first attempt rolled back")
	assert.Equal(t, 4, e.count(t, "SELECT count(*) FROM query_event"))
}

// Lines that are not JSON or have no kind are skipped and counted in the log.
func TestQuerylogIngestSkipsBadLines(t *testing.T) {
	e := newIngestEnv(t)
	e.chunk(t, "not json\n"+`{"t":1}`+"\n"+session.QuerylogSample)
	e.start(t)
	e.waitJob(t, 0, "completed")
	assert.Equal(t, 4, e.count(t, "SELECT count(*) FROM query_event"))
	assert.Contains(t, e.logs.String(), "skipped=2")
}

// A recording deleted before its job runs (retention), or a job whose org is
// not the session's, completes with no rows.
func TestQuerylogIngestRecordingGone(t *testing.T) {
	e := newIngestEnv(t)
	e.chunk(t, session.QuerylogSample)
	_, err := e.sys.Exec(t.Context(), "DELETE FROM recording WHERE session_id = $1", e.sid)
	require.NoError(t, err)
	e.start(t)
	e.waitJob(t, 0, "completed")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM query_event"))

	f := newIngestEnv(t) // the recording exists; only the job's org is foreign
	f.chunk(t, session.QuerylogSample)
	_, err = f.sys.Exec(t.Context(), "DELETE FROM river_job")
	require.NoError(t, err)
	foreign := dbtest.Seed(t, f.pool)
	_, err = f.client.Insert(t.Context(), session.QuerylogIngestArgs{Org: foreign.OrgID, SessionID: f.sid, Chunk: 0}, nil)
	require.NoError(t, err)
	f.start(t)
	f.waitJob(t, 0, "completed")
	assert.Zero(t, f.count(t, "SELECT count(*) FROM query_event"), "another org's job sees no recording")
}
