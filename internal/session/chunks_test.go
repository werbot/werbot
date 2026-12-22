package session_test

import (
	"errors"
	"io"
	"io/fs"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
)

// chunks are what Chunks passes on for sid in org.
func (e recEnv) chunks(t *testing.T, org uuid.UUID) (out []string, err error) {
	t.Helper()
	err = e.rec.Chunks(t.Context(), org, e.sid, func(seq int, gz []byte) error {
		assert.Len(t, out, seq)
		out = append(out, string(gz))
		return nil
	})
	return out, err
}

// TestChunks: the chunks of a finished recording come as the gateway sent them,
// from a sealed recording, a plain one and one in an own bucket. Another
// organization, an unfinished recording, a lost key, a changed or missing chunk
// and an error of the receiver are errors.
func TestChunks(t *testing.T) {
	a, b, p, _, _ := twoBuckets(t)
	gz, hashes := makeChunks(t, 3)
	want := []string{string(gz[0]), string(gz[1]), string(gz[2])}
	record := func(e recEnv, plain bool) recEnv {
		e.sid = e.f.StartSession(t, e.pool, e.f.MemberID)
		if plain {
			e.legacy(t, e.sid, e.f.OrgID)
		}
		e.ingestAll(t, gz, hashes)
		return e
	}
	own, legacy := record(a, false), record(a, true)
	delete(p.own, b.f.OrgID)
	sealed := record(b, false)
	_, err := own.chunks(t, a.f.OrgID)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "not finished")
	for _, e := range []recEnv{own, legacy, sealed} {
		require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
		got, err := e.chunks(t, e.f.OrgID)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	_, err = own.chunks(t, b.f.OrgID)
	require.ErrorIs(t, err, apperr.ErrNotFound)

	stop, n := errors.New("disk full"), 0
	err = own.rec.Chunks(t.Context(), a.f.OrgID, own.sid, func(int, []byte) error { n++; return stop })
	require.ErrorIs(t, err, stop)
	assert.Equal(t, 1, n)

	store, err := p.For(t.Context(), a.f.OrgID, bucketA, 1)
	require.NoError(t, err)
	version, err := store.Put(t.Context(), a.f.OrgID, own.sid, 1, []byte("changed"))
	require.NoError(t, err)
	a.exec(t, "UPDATE recording SET chunk_versions[2] = $2 WHERE session_id = $1", own.sid, version)
	got, err := own.chunks(t, a.f.OrgID)
	require.ErrorContains(t, err, "chunk does not open")
	assert.Equal(t, want[:1], got)
	a.exec(t, "UPDATE recording SET chunk_versions[2] = '99' WHERE session_id = $1", own.sid)
	_, err = own.chunks(t, a.f.OrgID)
	require.ErrorIs(t, err, fs.ErrNotExist)

	restore := b.breakKey(t, badKeys["lost"])
	b.keys.ForgetAll()
	got, err = sealed.chunks(t, b.f.OrgID)
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	assert.Empty(t, got)
	restore()
	got, err = sealed.chunks(t, b.f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// TestManifestBody: it is the manifest object that lies in the store, also for a
// recording without one and while the key and the bucket are gone.
func TestManifestBody(t *testing.T) {
	a, b, p, _, _ := twoBuckets(t)
	gz, hashes := makeChunks(t, 3)
	a.ingestAll(t, gz, hashes)
	_, err := a.rec.ManifestBody(t.Context(), a.f.OrgID, a.sid)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	require.NoError(t, a.finish(t, 3, sumLen(gz), hashes[2]))
	rc, err := p.own[a.f.OrgID].GetObject(t.Context(), session.ManifestKey(a.f.OrgID, a.sid))
	require.NoError(t, err)
	defer rc.Close()
	want, err := io.ReadAll(rc)
	require.NoError(t, err)
	delete(p.own, a.f.OrgID)
	a.breakKey(t, badKeys["lost"])
	a.keys.ForgetAll()
	got, err := a.rec.ManifestBody(t.Context(), a.f.OrgID, a.sid)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
	_, err = a.rec.ManifestBody(t.Context(), b.f.OrgID, a.sid)
	require.ErrorIs(t, err, apperr.ErrNotFound)
}
