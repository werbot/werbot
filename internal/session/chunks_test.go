package session_test

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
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

// TestChunksOfAnotherChain: two exchanged chunks of a plain recording open, so the
// receiver gets them and Chunks fails after the last one; those of a sealed
// recording do not open. A size that is not the recording's fails too.
func TestChunksOfAnotherChain(t *testing.T) {
	a, _, p, _, _ := twoBuckets(t)
	delete(p.own, a.f.OrgID)
	gz, hashes := makeChunks(t, 3)
	for enc, want := range map[int16]struct {
		err string
		got []string
	}{
		0: {"recording: the chunks are not those of its manifest", []string{string(gz[1]), string(gz[0]), string(gz[2])}},
		1: {"chunk does not open", nil},
	} {
		a.sid = a.f.StartSession(t, a.pool, a.f.MemberID)
		if enc == 0 {
			a.legacy(t, a.sid, a.f.OrgID)
		}
		a.ingestAll(t, gz, hashes)
		require.NoError(t, a.finish(t, 3, sumLen(gz), hashes[2]))
		_, err := a.chunks(t, a.f.OrgID)
		require.NoError(t, err, "positive control")
		if enc == 0 {
			a.exec(t, "UPDATE recording SET bytes = bytes + 1 WHERE session_id = $1", a.sid)
			_, err = a.chunks(t, a.f.OrgID)
			require.EqualError(t, err, want.err)
			a.exec(t, "UPDATE recording SET bytes = bytes - 1 WHERE session_id = $1", a.sid)
		}
		store, err := p.For(t.Context(), a.f.OrgID, "fs", enc)
		require.NoError(t, err)
		first, second := a.body(t, store, 0), a.body(t, store, 1)
		_, err = store.Put(t.Context(), a.f.OrgID, a.sid, 0, []byte(second))
		require.NoError(t, err)
		_, err = store.Put(t.Context(), a.f.OrgID, a.sid, 1, []byte(first))
		require.NoError(t, err)
		got, err := a.chunks(t, a.f.OrgID)
		require.ErrorContains(t, err, want.err)
		assert.Equal(t, want.got, got)
	}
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

// TestChunksTellDamage: a caller can tell a damaged recording and one with a
// missing chunk from a storage that did not answer or that refused, whose code it
// gets.
func TestChunksTellDamage(t *testing.T) {
	a, b, p, ofA, _ := twoBuckets(t)
	gz, hashes := makeChunks(t, 2)
	for _, e := range []recEnv{a, b} {
		e.ingestAll(t, gz, hashes)
		require.NoError(t, e.finish(t, 2, sumLen(gz), hashes[1]))
		_, err := e.chunks(t, e.f.OrgID)
		require.NoError(t, err, "positive control")
	}
	fails := func(want error, code string) {
		t.Helper()
		_, err := a.chunks(t, a.f.OrgID)
		for _, is := range []error{session.ErrChunkDamaged, session.ErrChain, fs.ErrNotExist, apperr.ErrUnavailable} {
			assert.Equal(t, is == want, errors.Is(err, is), "%v: %v", is, err) //nolint:errorlint // compares the sentinels
		}
		var answer interface{ ErrorCode() string }
		if code == "" {
			assert.NotErrorAs(t, err, &answer)
		} else if assert.ErrorAs(t, err, &answer) {
			assert.Equal(t, code, answer.ErrorCode())
		}
	}
	a.exec(t, "UPDATE recording SET bytes = bytes + 1 WHERE session_id = $1", a.sid)
	fails(session.ErrChain, "")
	a.exec(t, "UPDATE recording SET bytes = bytes - 1 WHERE session_id = $1", a.sid)

	store, err := p.For(t.Context(), a.f.OrgID, bucketA, 1)
	require.NoError(t, err)
	version, err := store.Put(t.Context(), a.f.OrgID, a.sid, 1, []byte("changed"))
	require.NoError(t, err)
	a.exec(t, "UPDATE recording SET chunk_versions[2] = $2 WHERE session_id = $1", a.sid, version)
	fails(session.ErrChunkDamaged, "")
	a.exec(t, "UPDATE recording SET chunk_versions[2] = '99' WHERE session_id = $1", a.sid)
	fails(fs.ErrNotExist, "")

	ofA.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Error(w, http.StatusForbidden, "AccessDenied")
		return true
	}
	fails(apperr.ErrUnavailable, "AccessDenied")
	_, err = b.chunks(t, b.f.OrgID)
	require.NoError(t, err, "B")
}

// TestChunksStoreWithoutCode: a file system that fails has no code.
func TestChunksStoreWithoutCode(t *testing.T) {
	e, _ := finishedEnv(t)
	_, err := e.chunks(t, e.f.OrgID)
	require.NoError(t, err, "positive control")
	e.store.down.Store(true)
	_, err = e.chunks(t, e.f.OrgID)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	var answer interface{ ErrorCode() string }
	require.ErrorAs(t, err, &answer)
	assert.Empty(t, answer.ErrorCode())
}
