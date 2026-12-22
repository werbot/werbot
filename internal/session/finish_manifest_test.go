package session_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
)

// lockEnv is a recEnv whose recordings go to a versioned memStore and queue
// recording.lock for locks on a River client that is not started.
type lockEnv struct {
	recEnv
	mem    *memStore
	locks  *session.Locks
	client *river.Client[pgx.Tx]
}

func newLockEnv(t *testing.T) *lockEnv {
	t.Helper()
	e := &lockEnv{recEnv: newRecEnv(t), mem: newMemStore(), locks: session.NewLocks()}
	e.store.RecordingStore = e.mem // recEnv helpers read through e.store
	logger := slog.New(slog.DiscardHandler)
	workers := river.NewWorkers()
	client, err := jobs.NewClient(e.pool, workers, session.RegisterRecordingJobs(workers, e.pool, session.StaticStores(e.mem, "s3"), e.keys, e.locks, nil, nil, logger), logger)
	require.NoError(t, err)
	e.client = client
	e.rec = session.NewRecordings(e.pool, session.StaticStores(e.mem, "s3"), e.keys, e.signer, client, e.locks) // the store itself: an ObjectLocker
	return e
}

// finished ingests 3 chunks and finishes the recording.
func (e *lockEnv) finished(t *testing.T) {
	t.Helper()
	gz, hashes := makeChunks(t, 3)
	e.ingestAll(t, gz, hashes)
	require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
}

func (e *lockEnv) versions(t *testing.T) (chunks []string, manifest *string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"SELECT chunk_versions, manifest_version FROM recording WHERE session_id = $1", e.sid).Scan(&chunks, &manifest))
	return chunks, manifest
}

func (e *lockEnv) lockJobs(t *testing.T) []map[string]any {
	t.Helper()
	var args []map[string]any
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT coalesce(jsonb_agg(args), '[]') FROM river_job
		WHERE kind = 'recording.lock' AND queue = $1`, jobs.QueueMaintenance).Scan(&args))
	return args
}

func TestIngestStoresVersions(t *testing.T) {
	e := newLockEnv(t)
	gz, hashes := makeChunks(t, 3)
	e.ingestAll(t, gz, hashes)
	got, _ := e.versions(t)
	assert.Equal(t, []string{"1", "2", "3"}, got)

	fsEnv := newRecEnv(t) // the file system keeps no versions
	fsEnv.ingestAll(t, gz, hashes)
	var fsVersions []string
	require.NoError(t, fsEnv.sys.QueryRow(t.Context(), "SELECT chunk_versions FROM recording WHERE session_id = $1", fsEnv.sid).Scan(&fsVersions))
	assert.Equal(t, []string{"", "", ""}, fsVersions)

	// a recording started before versions were kept gets none for later chunks
	legacy := newLockEnv(t)
	legacy.ingestAll(t, gz[:2], hashes[:2])
	_, err := legacy.sys.Exec(t.Context(), "UPDATE recording SET chunk_versions = '{}' WHERE session_id = $1", legacy.sid)
	require.NoError(t, err)
	require.NoError(t, legacy.ingest(t, 2, hashes[2], gz[2]))
	got, _ = legacy.versions(t)
	assert.Empty(t, got)
}

func TestFinishWritesManifestObject(t *testing.T) {
	e := newLockEnv(t)
	e.finished(t)
	_, mv := e.versions(t)
	require.NotNil(t, mv)
	body := e.mem.object(session.ManifestKey(e.f.OrgID, e.sid), *mv)
	require.NotNil(t, body)

	var obj struct {
		Version   int             `json:"version"`
		Manifest  json.RawMessage `json:"manifest"`
		Signature []byte          `json:"signature"`
		PublicKey []byte          `json:"public_key"`
	}
	require.NoError(t, json.Unmarshal(body, &obj))
	gz, hashes := makeChunks(t, 3)
	assert.Equal(t, 1, obj.Version)
	assert.Equal(t, string(session.NewManifest(e.sid, 3, sumLen(gz), hashes[2]).Canonical()), string(obj.Manifest))
	assert.Equal(t, []byte(e.signer.PublicKey()), obj.PublicKey)
	assert.True(t, ed25519.Verify(obj.PublicKey, obj.Manifest, obj.Signature), "the object verifies on its own")
	assert.Equal(t, e.signature(t), obj.Signature)
	assert.Contains(t, string(body), `"public_key":"`+base64.StdEncoding.EncodeToString(e.signer.PublicKey())+`"`)

	require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]), "a repeat is a no-op")
	assert.Equal(t, 1, e.mem.manifestPuts(), "a repeat writes no second object")
}

func TestReplayReadsPinnedVersions(t *testing.T) {
	e := newLockEnv(t)
	e.finished(t)
	e.mem.put(session.ChunkKey(e.f.OrgID, e.sid, 1), gzipOf(t, []byte("forged"))) // a newer version of chunk 1

	assert.Equal(t, session.Verification{Verified: true}, e.verify(t))
	w := e.replay(t, e.as(e.f.OwnerID), castPath(e.sid))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "chunk-0chunk-1chunk-2", w.Body.String())
	assert.Equal(t, "true", w.Header().Get(verifiedHeader))
}

func TestQuerylogReadsPinnedVersion(t *testing.T) {
	e := newIngestEnv(t)
	mem := newMemStore()
	e.store.RecordingStore = mem
	e.chunk(t, session.QuerylogSample)
	mem.put(session.ChunkKey(e.f.OrgID, e.sid, 0), gzipOf(t, []byte(jsonLine(t, map[string]any{"t": 1, "kind": "query", "sql": "forged"}))))
	e.start(t)
	e.waitJob(t, 0, "completed")
	assert.Contains(t, e.texts(t), "SELECT * FROM users", "the ingested version is read")
	assert.NotContains(t, e.texts(t), "forged")
}

func TestFinishQueuesLockJob(t *testing.T) {
	t.Run("without hooks", func(t *testing.T) {
		e := newLockEnv(t)
		e.finished(t)
		assert.Empty(t, e.lockJobs(t))
	})
	t.Run("with a hook", func(t *testing.T) {
		e := newLockEnv(t)
		e.locks.Add(&fakeHook{}, on)
		e.finished(t)
		assert.Equal(t, []map[string]any{{"org_id": e.f.OrgID.String(), "session_id": e.sid.String()}}, e.lockJobs(t))
		gz, hashes := makeChunks(t, 3)
		require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
		assert.Len(t, e.lockJobs(t), 1, "a repeat queues no second job")
	})
	t.Run("manifest object fails", func(t *testing.T) {
		e := newLockEnv(t)
		e.locks.Add(&fakeHook{}, on)
		e.mem.failPut = true
		gz, hashes := makeChunks(t, 3)
		e.ingestAll(t, gz, hashes)
		require.ErrorIs(t, e.finish(t, 3, sumLen(gz), hashes[2]), apperr.ErrUnavailable)
		assert.Empty(t, e.lockJobs(t))
		assert.Nil(t, e.signature(t), "nothing finished")
		assert.Zero(t, e.finishEvents(t))

		e.mem.failPut = false
		require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]), "the gateway's retry finishes")
		assert.Len(t, e.lockJobs(t), 1)
	})
}

// runLockJob starts the client and waits for the recording.lock job to reach state.
func (e *lockEnv) runLockJob(t *testing.T, state string) {
	t.Helper()
	require.NoError(t, e.client.Start(context.Background()))
	t.Cleanup(func() { _ = e.client.Stop(context.WithoutCancel(t.Context())) })
	require.Eventually(t, func() bool {
		var got string
		err := e.sys.QueryRow(context.Background(), "SELECT state FROM river_job WHERE kind = 'recording.lock'").Scan(&got)
		return err == nil && got == state
	}, 15*time.Second, 20*time.Millisecond, "recording.lock never %s", state)
}
