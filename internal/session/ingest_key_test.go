package session_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
)

// badKeys are ways in which the stored key of organization $1 fails.
var badKeys = map[string]string{
	"lost":    "DELETE FROM org_key WHERE org_id = $1",
	"damaged": "UPDATE org_key SET wrapped = 'damaged' WHERE org_id = $1",
	"unknown": "UPDATE org_key SET wrap_key_id = 'ffffffff' WHERE org_id = $1",
}

// breakKey breaks the stored key of e with sql; restore puts the row back.
func (e recEnv) breakKey(t *testing.T, sql string) (restore func()) {
	t.Helper()
	var wrapped []byte
	var id string
	var created time.Time
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT wrapped, wrap_key_id, created_at FROM org_key WHERE org_id = $1", e.f.OrgID).
		Scan(&wrapped, &id, &created))
	tag, err := e.sys.Exec(t.Context(), sql, e.f.OrgID)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	return func() {
		_, err := e.sys.Exec(t.Context(), `INSERT INTO org_key (org_id, wrapped, wrap_key_id, created_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (org_id) DO UPDATE SET wrapped = $2, wrap_key_id = $3, created_at = $4`, e.f.OrgID, wrapped, id, created)
		require.NoError(t, err)
	}
}

// kept requires that the gateway keeps what err refused and tries again. It
// stops for all sessions on connect.CodeUnavailable and goes on with the others
// on connect.CodeResourceExhausted.
func kept(t *testing.T, code connect.Code, err error) {
	t.Helper()
	require.Error(t, err)
	ce := apperr.ToConnect(err)
	require.Equal(t, code, connect.CodeOf(ce), "%v", err)
	assert.NotContains(t, ce.Error(), "orgkey")
	assert.NotContains(t, ce.Error(), "secretbox")
}

// TestIngestNoOrgKeyFailsClosed: while the key of the organization is lost,
// damaged or wrapped with an unknown key, no chunk is stored, plain or sealed,
// no key is made and no row changes: not for the next chunk of a recording, not
// for a new one, not for one that begins. The gateway keeps the chunks, and once
// the key is back it delivers them. Another organization goes on.
func TestIngestNoOrgKeyFailsClosed(t *testing.T) {
	for name, sql := range badKeys {
		t.Run(name, func(t *testing.T) {
			a, b, p, install := twoOrgs(t)
			a.asStream(t, "postgres")
			sid := a.f.StartSession(t, a.pool, a.f.MemberID)
			gz, hashes := makeChunks(t, 3)
			require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
			require.NoError(t, b.ingest(t, 0, hashes[0], gz[0]))
			begun := a.sid
			restore := a.breakKey(t, sql)
			a = a.restarted(t, p)
			before := a.snapshot(t, a.f.OrgID)

			kept(t, connect.CodeResourceExhausted, a.ingest(t, 1, hashes[1], gz[1]))
			a.sid = sid
			kept(t, connect.CodeResourceExhausted, a.ingest(t, 0, hashes[0], gz[0]))
			_, err := a.sys.Exec(t.Context(), "UPDATE session SET kind = 'stream' WHERE id = $1", sid)
			require.NoError(t, err)
			kept(t, connect.CodeResourceExhausted, a.begin(t))
			assert.Equal(t, before, a.snapshot(t, a.f.OrgID))
			for _, s := range []session.RecordingStore{install, install.WithPrefix("orgs/")} {
				old := a
				old.sid = begun
				assert.Empty(t, a.body(t, s, 0))
				assert.Empty(t, old.body(t, s, 1))
			}
			assert.Zero(t, p.held)
			for i := 1; i < 3; i++ {
				require.NoError(t, b.ingest(t, i, hashes[i], gz[i]))
			}
			require.NoError(t, b.finish(t, 3, sumLen(gz), hashes[2]))
			b.reads(t)

			restore()
			require.NoError(t, a.begin(t))
			require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
			a.sid = begun
			for i := 1; i < 3; i++ {
				require.NoError(t, a.ingest(t, i, hashes[i], gz[i]))
			}
			require.NoError(t, a.finish(t, 3, sumLen(gz), hashes[2]))
			assert.Equal(t, session.Verification{Verified: true}, a.verify(t))
		})
	}
}

// TestIngestKeyNotAnswered: while the database does not give the key, chunks
// are kept, and no transaction of the shared pool waits for it. Verification and
// replay say that a later try may work.
func TestIngestKeyNotAnswered(t *testing.T) {
	a, _, p, _ := twoOrgs(t)
	gz, hashes := makeChunks(t, 2)
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
	a = a.restarted(t, p)
	tx, err := a.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "LOCK TABLE org_key IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		done <- a.rec.IngestChunk(t.Context(), a.f.OrgID, a.f.InstanceID, a.sid, 1, hashes[1], gz[1])
	}()
	require.Eventually(t, func() bool { return a.keys.Pool().Stat().AcquiredConns() == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Zero(t, a.pool.Stat().AcquiredConns(), "nobody holds a shared connection meanwhile")
	kept(t, connect.CodeUnavailable, <-done)
	_, err = a.rec.Verify(t.Context(), a.f.Principal(a.f.OwnerID), a.sid)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(err)), "%v", err)
	w := a.replay(t, a.as(a.f.OwnerID), castPath(a.sid))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, "the encryption key of the organization cannot be read now, try again\n", w.Body.String())
	require.NoError(t, tx.Rollback(t.Context()))
	chunks, _, _ := a.row(t, a.sid)
	assert.Equal(t, 1, chunks)
	require.NoError(t, a.ingest(t, 1, hashes[1], gz[1]))
}

// TestReadLostKey: a recording whose key is lost, damaged or not known is not
// called changed: the verification and the replay name the key, also after
// another part of the server made a new key in its place. Nothing is changed,
// and with the old key back the recording reads again. A chunk that was changed
// is still told from it.
func TestReadLostKey(t *testing.T) {
	for name, sql := range badKeys {
		t.Run(name, func(t *testing.T) {
			a, b, p, install := twoOrgs(t)
			gz, hashes := makeChunks(t, 3)
			for _, e := range []recEnv{a, b} {
				e.ingestAll(t, gz, hashes)
				require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
				e.reads(t)
			}
			restore := a.breakKey(t, sql)
			unread := func(e recEnv) {
				t.Helper()
				before := e.snapshot(t, e.f.OrgID)
				e.keyNamed(t)
				assert.Equal(t, before, e.snapshot(t, e.f.OrgID))
				assert.NotEmpty(t, e.body(t, install.WithPrefix("orgs/"), 0))
			}
			unread(a.restarted(t, p))
			if name == "lost" {
				other := a.restarted(t, p)
				_, _, err := other.keys.Seal(t.Context(), a.f.OrgID, []byte("a secret entered again"))
				require.NoError(t, err)
				unread(other)
			}
			b.restarted(t, p).reads(t)
			restore()
			back := a.restarted(t, p)
			back.reads(t)
			_, err := install.WithPrefix("orgs/").Put(t.Context(), a.f.OrgID, a.sid, 0, []byte("changed"))
			require.NoError(t, err)
			assert.Equal(t, session.Verification{Reason: session.ReasonChainMismatch}, back.verify(t))
		})
	}
}

// TestIngestFirstKey: the first recording of an organization makes its key, and
// only a recording that is sealed keeps a lost one from being replaced.
func TestIngestFirstKey(t *testing.T) {
	a, b, _, _ := twoOrgs(t)
	gz, hashes := makeChunks(t, 1)
	keys := func(org uuid.UUID) (n int) {
		require.NoError(t, a.sys.QueryRow(t.Context(), "SELECT count(*) FROM org_key WHERE org_id = $1", org).Scan(&n))
		return n
	}
	a.legacy(t, a.sid, a.f.OrgID)
	require.Zero(t, keys(a.f.OrgID))
	a.sid = a.f.StartSession(t, a.pool, a.f.MemberID)
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
	assert.Equal(t, 1, keys(a.f.OrgID))
	assert.Zero(t, keys(b.f.OrgID))
}

// TestIngestCachedKey: with the key in memory a chunk costs no query for it.
func TestIngestCachedKey(t *testing.T) {
	a, _, _, _ := twoOrgs(t)
	gz, hashes := makeChunks(t, 3)
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
	asked := a.keys.Pool().Stat().AcquireCount()
	require.Positive(t, asked)
	require.NoError(t, a.ingest(t, 1, hashes[1], gz[1]))
	require.NoError(t, a.ingest(t, 2, hashes[2], gz[2]))
	assert.Equal(t, asked, a.keys.Pool().Stat().AcquireCount())
}
