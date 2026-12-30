package session_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

// opened is chunk seq of e in its store, opened by another server.
func (e recEnv) opened(t *testing.T, seq int) []byte {
	t.Helper()
	obj, err := e.object(t, seq)
	require.NoError(t, err)
	a, _, err := orgKeys(t, e.pool, e.box).OpenAEAD(t.Context(), e.f.OrgID, orgkey.PurposeRecording, e.sid)
	require.NoError(t, err)
	gz, err := a.Open(nil, nil, obj, fmt.Appendf(nil, "%s|%s|%d", e.f.OrgID, e.sid, seq))
	require.NoError(t, err)
	return gz
}

// legacy inserts the row of recording sid as v1.2.0 did.
func (e recEnv) legacy(t *testing.T, sid, org uuid.UUID) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), "INSERT INTO recording (session_id, org_id, store) VALUES ($1, $2, 'fs')", sid, org)
	require.NoError(t, err)
}

// snapshot is the recording rows and the key of org as text.
func (e recEnv) snapshot(t *testing.T, org uuid.UUID) (s string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT
		(SELECT coalesce(string_agg(r::text, ' ' ORDER BY session_id), '') FROM recording r WHERE org_id = $1) ||
		(SELECT coalesce(string_agg(k::text, ' '), ' no key') FROM org_key k WHERE org_id = $1)`, org).Scan(&s))
	return s
}

// twoOrgs are two organizations on one server with stores p, each with an open session.
func twoOrgs(t *testing.T) (a, b recEnv, p *places, install *recstore.FS) {
	t.Helper()
	a = newRecEnv(t)
	p, install = newPlaces(t)
	a.rec = session.NewRecordings(a.pool, p, a.keys, a.signer, nil, nil)
	b = a
	b.f = dbtest.Seed(t, a.pool)
	b.sid = b.f.StartSession(t, b.pool, b.f.MemberID)
	return a, b, p, install
}

// restarted is e on a server that has no key in memory.
func (e recEnv) restarted(t *testing.T, p session.Stores) recEnv {
	t.Helper()
	e.keys = orgKeys(t, e.pool, e.box)
	e.rec = session.NewRecordings(e.pool, p, e.keys, e.signer, nil, nil)
	return e
}

// body is the object of chunk seq of e in s, "" without one.
func (e recEnv) body(t *testing.T, s session.RecordingStore, seq int) string {
	t.Helper()
	rc, err := s.Get(t.Context(), e.f.OrgID, e.sid, seq, "")
	if err != nil {
		return ""
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	return string(b)
}

// reads requires that e verifies and replays the chunks 0, 1 and 2.
func (e recEnv) reads(t *testing.T) {
	t.Helper()
	assert.Equal(t, session.Verification{Verified: true}, e.verify(t))
	w := e.replay(t, e.as(e.f.OwnerID), castPath(e.sid))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "true", w.Header().Get(verifiedHeader))
	assert.Equal(t, "chunk-0chunk-1chunk-2", w.Body.String())
}

// TestIngestEncryptsChunks: a new recording is stored sealed under orgs/, 28
// bytes longer for each chunk and without the plain text; the hash chain and
// the size stay those of the chunks as sent, the manifest is readable without a
// key. Verification and replay work, also on another server.
func TestIngestEncryptsChunks(t *testing.T) {
	a, b, p, install := twoOrgs(t)
	gz, hashes := makeChunks(t, 3)
	for _, e := range []recEnv{a, b} {
		e.ingestAll(t, gz, hashes)
		require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
		chunks, size, last := e.row(t, e.sid)
		assert.Equal(t, 3, chunks)
		assert.Equal(t, sumLen(gz), size)
		assert.Equal(t, hashes[2], last)
		var enc int
		require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT enc_version FROM recording WHERE session_id = $1", e.sid).Scan(&enc))
		assert.Equal(t, 1, enc)
		for i := range gz {
			obj := e.body(t, install.WithPrefix("orgs/"), i)
			assert.Len(t, obj, len(gz[i])+28)
			assert.NotContains(t, obj, string(gz[i]))
			assert.NotContains(t, obj, "chunk-")
			assert.Empty(t, e.body(t, install, i), "the place of plain recordings")
		}
		rc, err := install.GetObject(t.Context(), "orgs/"+session.ManifestKey(e.f.OrgID, e.sid))
		require.NoError(t, err)
		manifest, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		assert.Contains(t, string(manifest), e.sid.String())
	}
	for _, e := range []recEnv{a, b, a.restarted(t, p), b.restarted(t, p)} {
		e.reads(t)
	}
	assert.Zero(t, p.held)
}

// TestIngestLegacyRecordingStaysPlain: a recording that v1.2.0 began, with no
// chunk yet or with some, goes on plain at its old place to the end and needs
// no key. The next recording of the organization is sealed.
func TestIngestLegacyRecordingStaysPlain(t *testing.T) {
	for _, before := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d chunks before", before), func(t *testing.T) {
			a, b, p, install := twoOrgs(t)
			gz, hashes := makeChunks(t, 3)
			a.legacy(t, a.sid, a.f.OrgID)
			if before > 0 {
				_, err := install.Put(t.Context(), a.f.OrgID, a.sid, 0, gz[0])
				require.NoError(t, err)
				_, err = a.sys.Exec(t.Context(), "UPDATE recording SET chunks = 1, bytes = $2, last_hash = $3, chunk_versions = '{\"\"}' WHERE session_id = $1",
					a.sid, len(gz[0]), hashes[0])
				require.NoError(t, err)
			}
			for i := before; i < 3; i++ {
				require.NoError(t, a.ingest(t, i, hashes[i], gz[i]))
			}
			require.NoError(t, a.finish(t, 3, sumLen(gz), hashes[2]))
			for i := range gz {
				assert.Equal(t, string(gz[i]), a.body(t, install, i))
				assert.Empty(t, a.body(t, install.WithPrefix("orgs/"), i))
			}
			_, err := a.sys.Exec(t.Context(), "DELETE FROM org_key WHERE org_id = $1", a.f.OrgID)
			require.NoError(t, err)
			a.restarted(t, p).reads(t)

			next := a.restarted(t, p)
			next.sid = a.f.StartSession(t, a.pool, a.f.MemberID)
			for _, e := range []recEnv{next, b} {
				e.ingestAll(t, gz, hashes)
				require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
				assert.Len(t, e.body(t, install.WithPrefix("orgs/"), 0), len(gz[0])+28)
				e.reads(t)
			}
			a.reads(t)
		})
	}
}

// TestChunkAADBindsPosition: a sealed chunk put at another place, from the same
// recording, from another one of the organization or from another organization,
// fails the verification and is not served.
func TestChunkAADBindsPosition(t *testing.T) {
	a, b, p, install := twoOrgs(t)
	other := a
	other.sid = a.f.StartSession(t, a.pool, a.f.MemberID)
	gz, hashes := makeChunks(t, 3)
	for _, e := range []recEnv{a, other, b} {
		e.ingestAll(t, gz, hashes)
		require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
	}
	stored := install.WithPrefix("orgs/")
	own, ofB := a.body(t, stored, 1), b.snapshot(t, b.f.OrgID)
	put := func(body string) {
		_, err := stored.Put(t.Context(), a.f.OrgID, a.sid, 1, []byte(body))
		require.NoError(t, err)
	}
	for name, body := range map[string]string{
		"another place":        a.body(t, stored, 2),
		"another session":      other.body(t, stored, 1),
		"another organization": b.body(t, stored, 1),
		"plain":                string(gz[1]),
	} {
		t.Run(name, func(t *testing.T) {
			a.reads(t)
			put(body)
			assert.Equal(t, session.Verification{Reason: session.ReasonChainMismatch}, a.verify(t))
			w := a.replay(t, a.as(a.f.OwnerID), castPath(a.sid))
			assert.Equal(t, "false", w.Header().Get(verifiedHeader))
			assert.Equal(t, "chunk-0", w.Body.String())
			put(own)
		})
	}
	b.reads(t)
	other.reads(t)
	assert.Equal(t, ofB, b.snapshot(t, b.f.OrgID))
	assert.Zero(t, p.held)
}

// endless answers every Get with a body that never ends.
type endless struct{ session.RecordingStore }

func (endless) Get(context.Context, uuid.UUID, uuid.UUID, int, string) (io.ReadCloser, error) {
	return io.NopCloser(zeros{}), nil
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// TestReadChunkSizes: the largest chunk that is accepted reads again, plain and
// sealed. A longer object is not read to its end.
func TestReadChunkSizes(t *testing.T) {
	for _, kind := range []string{"plain", "sealed"} {
		t.Run(kind, func(t *testing.T) {
			e := newRecEnv(t)
			if kind == "plain" {
				e.legacy(t, e.sid, e.f.OrgID)
			}
			gz := make([]byte, session.MaxChunkGz)
			_, _ = rand.Read(gz)
			hash := hashchain.Next(hashchain.Genesis(), gz)
			require.NoError(t, e.ingest(t, 0, hash, gz))
			require.NoError(t, e.finish(t, 1, session.MaxChunkGz, hash))
			assert.Equal(t, session.Verification{Verified: true}, e.verify(t))
			e.store.RecordingStore = endless{}
			assert.Equal(t, session.Verification{Reason: session.ReasonChainMismatch}, e.verify(t))
		})
	}
}
