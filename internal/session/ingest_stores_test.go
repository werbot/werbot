package session_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

// inStore counts the chunks 0, 1 and 2 of e in s.
func (e recEnv) inStore(t *testing.T, s session.RecordingStore) (n int) {
	t.Helper()
	for i := range 3 {
		if e.body(t, s, i) != "" {
			n++
		}
	}
	return n
}

// TestIngestUsesOrgStorage: the recording of an organization with a bucket of
// its own goes there, chunks and manifest, sealed, and is read from there. Every
// request to it has a limit, every upload takes a place. Another organization
// stays in the store of the installation.
func TestIngestUsesOrgStorage(t *testing.T) {
	a, b, p, install := twoOrgs(t)
	own := recstore.NewFS(t.TempDir())
	p.own[a.f.OrgID] = ownBucket{own, bucketA}
	gz, hashes := makeChunks(t, 3)
	for _, e := range []recEnv{a, b} {
		e.ingestAll(t, gz, hashes)
		require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
	}
	assert.Equal(t, []bool{true, true, true, true}, p.opened, "the settings and the secret count for the limit of an upload")
	a.reads(t)
	b.reads(t)
	assert.Equal(t, [4]int{3, 0, 0, 3}, [4]int{a.inStore(t, own), b.inStore(t, own), a.inStore(t, install.WithPrefix("orgs/")), b.inStore(t, install.WithPrefix("orgs/"))})
	assert.Len(t, a.body(t, own, 0), len(gz[0])+28)
	_, err := own.GetObject(t.Context(), session.ManifestKey(a.f.OrgID, a.sid))
	require.NoError(t, err)
	for e, want := range map[recEnv]string{a: bucketA, b: "fs"} {
		_, kind, _, _ := e.recording(t)
		assert.Equal(t, want, kind)
	}
	assert.Len(t, p.deadline, 4+2*3)
	assert.NotContains(t, p.deadline, false)
	assert.Equal(t, [2]int{2 * 4, 0}, [2]int{p.taken, p.held})
}

// TestIngestStoreFixedAtFirstChunk: a recording stays in the store it began in
// when the organization gets a bucket of its own or gives it up meanwhile; the
// next recording goes to the new place.
func TestIngestStoreFixedAtFirstChunk(t *testing.T) {
	a, _, p, install := twoOrgs(t)
	own, sealed := recstore.NewFS(t.TempDir()), install.WithPrefix("orgs/")
	gz, hashes := makeChunks(t, 3)
	begin := func() (e recEnv) {
		e = a
		e.sid = a.f.StartSession(t, a.pool, a.f.MemberID)
		require.NoError(t, e.ingest(t, 0, hashes[0], gz[0]))
		return e
	}
	end := func(e recEnv) {
		require.NoError(t, e.ingest(t, 1, hashes[1], gz[1]))
		require.NoError(t, e.ingest(t, 2, hashes[2], gz[2]))
		require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
	}
	first := begin()
	p.own[a.f.OrgID] = ownBucket{own, bucketA}
	second := begin()
	end(first)
	end(second)
	first.reads(t)
	second.reads(t)
	assert.Equal(t, [4]int{3, 0, 0, 3}, [4]int{first.inStore(t, sealed), first.inStore(t, own), second.inStore(t, sealed), second.inStore(t, own)})
	delete(p.own, a.f.OrgID)
	third := begin()
	end(third)
	third.reads(t)
	assert.Equal(t, 3, third.inStore(t, sealed))

	_, err := second.rec.Verify(t.Context(), a.f.Principal(a.f.OwnerID), second.sid)
	require.ErrorIs(t, err, apperr.ErrUnavailable, "its bucket is not configured")
}

// TestIngestBucketChanged: when the organization takes another bucket or none
// while a recording runs, no chunk of it is stored anywhere, no manifest either,
// and the gateway keeps them. With the first bucket back the recording goes on
// whole.
func TestIngestBucketChanged(t *testing.T) {
	a, b, p, install := twoOrgs(t)
	first, other := recstore.NewFS(t.TempDir()), recstore.NewFS(t.TempDir())
	p.own[a.f.OrgID] = ownBucket{first, bucketA}
	gz, hashes := makeChunks(t, 3)
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
	require.NoError(t, b.ingest(t, 0, hashes[0], gz[0]))
	before, ofB := a.snapshot(t, a.f.OrgID), b.snapshot(t, b.f.OrgID)
	for _, change := range []func(){
		func() { p.own[a.f.OrgID] = ownBucket{other, bucketB} },
		func() { delete(p.own, a.f.OrgID) },
	} {
		change()
		kept(t, connect.CodeResourceExhausted, a.ingest(t, 1, hashes[1], gz[1]))
		kept(t, connect.CodeResourceExhausted, a.finish(t, 1, int64(len(gz[0])), hashes[0]))
		assert.Equal(t, before, a.snapshot(t, a.f.OrgID))
		assert.Equal(t, [3]int{1, 0, 0}, [3]int{a.inStore(t, first), a.inStore(t, other), a.inStore(t, install.WithPrefix("orgs/"))})
	}
	assert.Equal(t, ofB, b.snapshot(t, b.f.OrgID))
	p.own[a.f.OrgID] = ownBucket{first, bucketA}
	for _, e := range []recEnv{a, b} {
		require.NoError(t, e.ingest(t, 1, hashes[1], gz[1]))
		require.NoError(t, e.ingest(t, 2, hashes[2], gz[2]))
		require.NoError(t, e.finish(t, 3, sumLen(gz), hashes[2]))
		e.reads(t)
	}
}

// TestIngestStoresFailClosed: when Stores cannot name the store or has no place,
// the gateway keeps the chunk, whatever the error is, and nothing is stored. It
// stops for its other sessions only when the database does not answer. The text
// of an error that is not for callers is not passed on.
func TestIngestStoresFailClosed(t *testing.T) {
	a, b, p, install := twoOrgs(t)
	gz, hashes := makeChunks(t, 2)
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
	next := a
	next.sid = a.f.StartSession(t, a.pool, a.f.MemberID)
	before := a.snapshot(t, a.f.OrgID)
	for _, failing := range []string{"Acquire", "Current", "For"} {
		for _, tc := range []struct {
			cause error
			code  connect.Code
			text  string
		}{
			{fmt.Errorf("settings: %w", &pgconn.PgError{Message: "postgres.internal"}), connect.CodeUnavailable, "recording store: unavailable"},
			{errors.New("bad endpoint"), connect.CodeResourceExhausted, "recording store: unavailable"},
			{fmt.Errorf("limit reached: %w", apperr.ErrFailedPrecondition), connect.CodeResourceExhausted, "recording store: unavailable"},
			{fmt.Errorf("no place in own bucket: %w", apperr.ErrUnavailable), connect.CodeResourceExhausted, "recording store: no place in own bucket: unavailable"},
			{fmt.Errorf("secret: %w", orgkey.ErrNoKey), connect.CodeResourceExhausted, "the encryption key of the organization cannot be read; ask the operator"},
		} {
			p.failing, p.fail = failing, tc.cause
			answers := []error{next.ingest(t, 0, hashes[0], gz[0])}
			if failing != "Current" {
				answers = append(answers, a.ingest(t, 1, hashes[1], gz[1]), a.finish(t, 1, int64(len(gz[0])), hashes[0]))
			}
			for _, err := range answers {
				kept(t, tc.code, err)
				assert.ErrorContains(t, err, tc.text)
				assert.NotContains(t, err.Error(), "postgres.internal")
			}
		}
	}
	p.failing = ""
	assert.Equal(t, before, a.snapshot(t, a.f.OrgID))
	assert.Equal(t, [2]int{1, 0}, [2]int{a.inStore(t, install.WithPrefix("orgs/")), next.inStore(t, install.WithPrefix("orgs/"))})
	assert.Zero(t, p.held)
	require.NoError(t, next.ingest(t, 0, hashes[0], gz[0]))
	require.NoError(t, a.ingest(t, 1, hashes[1], gz[1]))
	require.NoError(t, b.ingest(t, 0, hashes[0], gz[0]))
}

// refusing fails every Put with err.
type refusing struct {
	recstore.Bucket
	err error
}

func (r refusing) Put(context.Context, uuid.UUID, uuid.UUID, int, []byte) (string, error) {
	return "", r.err
}

// TestIngestPutFails: a chunk that a store does not take is kept, also when its
// error looks like a refusal, on which the gateway would give the recording up.
// For the storage of the installation the gateway stops, for an own bucket it
// goes on with its other sessions.
func TestIngestPutFails(t *testing.T) {
	a, b, p, _ := twoOrgs(t)
	gz, hashes := makeChunks(t, 1)
	refusal := fmt.Errorf("access denied: %w", apperr.ErrPermissionDenied)
	p.own[a.f.OrgID] = ownBucket{refusing{recstore.NewFS(t.TempDir()), refusal}, bucketA}
	kept(t, connect.CodeResourceExhausted, a.ingest(t, 0, hashes[0], gz[0]))
	p.own[a.f.OrgID] = ownBucket{recstore.NewFS(t.TempDir()), bucketA}
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))

	install := refusing{recstore.NewFS(t.TempDir()), refusal}
	b.rec = session.NewRecordings(b.pool, session.StaticStores(install, "fs"), b.keys, b.signer, nil, nil)
	kept(t, connect.CodeUnavailable, b.ingest(t, 0, hashes[0], gz[0]))
	b.rec = a.rec
	require.NoError(t, b.ingest(t, 0, hashes[0], gz[0]))
}
