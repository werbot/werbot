package session_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// replaceKey loses the key of e, and another server makes a new one for a
// secret. restore puts the lost one back.
func (e recEnv) replaceKey(t *testing.T) (restore func()) {
	t.Helper()
	restore = e.breakKey(t, badKeys["lost"])
	_, _, err := orgKeys(t, e.pool, e.box).Seal(t.Context(), e.f.OrgID, []byte("a secret entered again"))
	require.NoError(t, err)
	return restore
}

// keyNamed requires that verification and replay of e name the key and give no
// verdict on the recording.
func (e recEnv) keyNamed(t *testing.T) {
	t.Helper()
	v, err := e.rec.Verify(t.Context(), e.f.Principal(e.f.OwnerID), e.sid)
	require.EqualError(t, err, "the encryption key of the organization cannot be read; ask the operator")
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(apperr.ToConnect(err)))
	assert.Empty(t, v)
	w := e.replay(t, e.as(e.f.OwnerID), castPath(e.sid))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, "the encryption key of the organization cannot be read; ask the operator\n", w.Body.String())
	assert.Empty(t, w.Header().Get(verifiedHeader))
}

// TestIngestKeyReplaced: when the key is lost while a recording runs and another
// one is made in its place, no chunk is sealed with the new one: the gateway
// keeps them. A recording that begins now has the new key. With the first key
// back the first recording goes on and has one key to its end.
func TestIngestKeyReplaced(t *testing.T) {
	a, b, p, install := twoOrgs(t)
	gz, hashes := makeChunks(t, 3)
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
	require.NoError(t, b.ingest(t, 0, hashes[0], gz[0]))
	restore := a.replaceKey(t)
	before, ofB := a.snapshot(t, a.f.OrgID), b.snapshot(t, b.f.OrgID)
	now := a.restarted(t, p)
	kept(t, connect.CodeResourceExhausted, now.ingest(t, 1, hashes[1], gz[1]))
	assert.Equal(t, before, a.snapshot(t, a.f.OrgID))
	assert.Equal(t, 1, a.inStore(t, install.WithPrefix("orgs/")))
	now.keyNamed(t)

	next := now
	next.sid = a.f.StartSession(t, a.pool, a.f.MemberID)
	next.ingestAll(t, gz, hashes)
	require.NoError(t, next.finish(t, 3, sumLen(gz), hashes[2]))
	next.reads(t)
	assert.Equal(t, ofB, b.snapshot(t, b.f.OrgID))

	restore()
	back := a.restarted(t, p)
	require.NoError(t, back.ingest(t, 1, hashes[1], gz[1]))
	require.NoError(t, back.ingest(t, 2, hashes[2], gz[2]))
	require.NoError(t, back.finish(t, 3, sumLen(gz), hashes[2]))
	back.reads(t)
	next.rec = back.rec
	next.keyNamed(t)
}

// TestIngestLostKeyInMemory: a server that still has the lost key in memory
// records with it. A server with the new key names the key and never calls the
// recording changed; with the lost key back it reads.
func TestIngestLostKeyInMemory(t *testing.T) {
	a, b, p, install := twoOrgs(t)
	gz, hashes := makeChunks(t, 3)
	first := a
	first.sid = a.f.StartSession(t, a.pool, a.f.MemberID)
	first.ingestAll(t, gz, hashes) // the key is in memory now
	b.ingestAll(t, gz, hashes)
	restore := a.replaceKey(t)
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
	other := a.restarted(t, p)
	other.keyNamed(t)
	kept(t, connect.CodeResourceExhausted, other.ingest(t, 1, hashes[1], gz[1]))
	assert.Equal(t, 1, a.inStore(t, install.WithPrefix("orgs/")))
	require.NoError(t, a.ingest(t, 1, hashes[1], gz[1]))
	require.NoError(t, a.ingest(t, 2, hashes[2], gz[2]))
	require.NoError(t, a.finish(t, 3, sumLen(gz), hashes[2]))
	a.reads(t)
	other.keyNamed(t)
	restore()
	a.restarted(t, p).reads(t)
	require.NoError(t, b.finish(t, 3, sumLen(gz), hashes[2]))
	b.reads(t)
}

// TestReadLostKeyOwnBucket: the lost key is named also when the recording is in
// an own bucket, which cannot be opened without that key.
func TestReadLostKeyOwnBucket(t *testing.T) {
	a, b, p, install := twoOrgs(t)
	p.own[a.f.OrgID] = ownBucket{install.WithPrefix("own/"), bucketA}
	gz, hashes := makeChunks(t, 3)
	for _, e := range []recEnv{a, b} {
		e.ingestAll(t, gz, hashes)
		require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
		e.reads(t)
	}
	restore := a.breakKey(t, badKeys["lost"])
	a = a.restarted(t, p)
	p.failing, p.fail = "For", fmt.Errorf("the store was asked before the key: %w", apperr.ErrUnavailable)
	a.keyNamed(t)
	_, err := a.rec.Verify(t.Context(), a.f.Principal(a.f.OwnerID), a.sid)
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	p.failing = ""
	restore()
	a.reads(t)
	b.reads(t)
}

// TestIngestExistingRowNeedsNoNewKey: chunk 0 needs the key only for a recording
// that it begins. A chunk 0 sent twice was accepted, and a recording that v1.2.0
// began without a chunk goes on, also while the key is lost.
func TestIngestExistingRowNeedsNoNewKey(t *testing.T) {
	a, b, p, install := twoOrgs(t)
	gz, hashes := makeChunks(t, 1)
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
	require.NoError(t, b.ingest(t, 0, hashes[0], gz[0]))
	a.breakKey(t, badKeys["lost"])
	a = a.restarted(t, p)
	before := a.snapshot(t, a.f.OrgID)
	require.ErrorIs(t, a.ingest(t, 0, hashes[0], gz[0]), apperr.ErrAlreadyExists)
	assert.Equal(t, before, a.snapshot(t, a.f.OrgID))
	old, begins := a, a
	old.sid, begins.sid = a.f.StartSession(t, a.pool, a.f.MemberID), a.f.StartSession(t, a.pool, a.f.MemberID)
	old.legacy(t, old.sid, a.f.OrgID)
	require.NoError(t, old.ingest(t, 0, hashes[0], gz[0]))
	assert.Equal(t, string(gz[0]), old.body(t, install, 0))
	kept(t, connect.CodeResourceExhausted, begins.ingest(t, 0, hashes[0], gz[0]))
	require.ErrorIs(t, b.ingest(t, 0, hashes[0], gz[0]), apperr.ErrAlreadyExists)
}

// TestBeginBesideFirstRecording: a recording that finds no key while another one
// makes it takes that key: it does not report a lost one.
func TestBeginBesideFirstRecording(t *testing.T) {
	a, b, _, _ := twoOrgs(t)
	a.asStream(t, "postgres")
	other := a.f.StartSession(t, a.pool, a.f.MemberID)
	tx, err := a.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), "LOCK TABLE recording IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- a.rec.Begin(t.Context(), a.f.OrgID, a.sid) }()
	require.Eventually(t, func() bool { // it found no key and asks for recordings
		var waiting bool
		err := a.sys.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = 'recording'::regclass AND NOT granted)").Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 5*time.Millisecond)
	_, keyID, err := orgKeys(t, a.pool, a.box).AEAD(t.Context(), a.f.OrgID, orgkey.PurposeRecording, other)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "INSERT INTO recording (session_id, org_id, store, enc_version, enc_key) VALUES ($1, $2, 'fs', 1, $3)", other, a.f.OrgID, keyID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	require.NoError(t, <-done)
	key := func(sid uuid.UUID) (id string) {
		require.NoError(t, a.sys.QueryRow(t.Context(), "SELECT enc_key FROM recording WHERE session_id = $1", sid).Scan(&id))
		return id
	}
	assert.Equal(t, keyID, key(a.sid))
	gz, hashes := makeChunks(t, 1)
	require.NoError(t, b.ingest(t, 0, hashes[0], gz[0]))
	assert.NotEqual(t, keyID, key(b.sid))
}
