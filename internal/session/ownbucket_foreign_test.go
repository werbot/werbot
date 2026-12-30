package session_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk/recordings"
)

// backSoon answers every request as a proxy does whose bucket is away.
func backSoon(w http.ResponseWriter, _ *http.Request) bool {
	w.Header().Set("Content-Type", "text/html")
	_, _ = io.WriteString(w, "<!DOCTYPE html><html><body>We will be back soon</body></html>")
	return true
}

// TestForeignHostStoresNothing: while the host of an own bucket answers each
// request with a page and 200, no chunk and no manifest is accepted; the gateway
// keeps them, and with the bucket back the recording goes on whole. A finished
// one is not called damaged. B goes on.
func TestForeignHostStoresNothing(t *testing.T) {
	a, b, _, ofA, _ := twoBuckets(t)
	gz, hashes := makeChunks(t, 3)
	away := func(call func() error) {
		t.Helper()
		_, _, before, began := a.recording(t)
		ofA.Intercept = backSoon
		kept(t, connect.CodeResourceExhausted, call())
		ofA.Intercept = nil
		_, _, chunks, ok := a.recording(t)
		assert.Equal(t, before, chunks)
		assert.Equal(t, began, ok)
	}
	for i := range gz {
		away(func() error { return a.ingest(t, i, hashes[i], gz[i]) })
		require.NoError(t, a.ingest(t, i, hashes[i], gz[i]))
	}
	finish := func() error { return a.finish(t, 3, sumLen(gz), hashes[2]) }
	away(finish)
	require.NoError(t, finish())
	a.reads(t)

	ofA.Intercept = backSoon
	_, err := a.rec.Verify(t.Context(), a.f.Principal(a.f.OwnerID), a.sid)
	require.ErrorContains(t, err, "not an S3 answer")
	b.ingestAll(t, gz, hashes)
	require.NoError(t, b.finish(t, 3, sumLen(gz), hashes[2]))
	b.reads(t)
}

// TestForeignHostDeletesNothing: the retention keeps a recording whose bucket
// answers with a page, row and objects, and warns; it goes when the bucket is back.
func TestForeignHostDeletesNothing(t *testing.T) {
	a, b, p, ofA, ofB := twoBuckets(t)
	warned := warnings(t)
	own, inB := a.old(t, p, bucketA, 1, "2 days"), b.old(t, p, bucketB, 1, "2 days")
	a.keep1Day(t)
	b.keep1Day(t)
	ofA.Intercept = backSoon
	n, err := a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "that of B")
	assert.Zero(t, inB.objects(ofB))
	assert.True(t, own.hasRecording(t))
	assert.Equal(t, 2, own.objects(ofA))
	lines, text := warned(a.f.OrgID)
	assert.Equal(t, 1, lines, text)
	assert.Contains(t, text, "not an S3 answer")

	ofA.Intercept = nil
	n, err = a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, own.hasRecording(t))
	assert.Zero(t, own.objects(ofA))
}

// configHook locks as the module WORM does: it asks what the store can do first.
type configHook struct {
	fakeHook
	store recordings.Store
}

func (h *configHook) OnFinish(ctx context.Context, r recordings.Recording) (time.Time, error) {
	if _, err := h.store.LockConfigOf(tenancy.WithOrg(ctx, r.OrgID), r.Objects[0]); err != nil {
		return time.Time{}, err
	}
	return h.fakeHook.OnFinish(ctx, r)
}

// TestForeignHostLocksNothing: a page is neither a lock, a hold nor a bucket that
// cannot lock: each call of a module fails, and the lock job fails and is tried again.
func TestForeignHostLocksNothing(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	ofA.LockXML = "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"
	own, store := a.old(t, p, bucketA, 1, "1 day"), a.rec.ModuleStore()
	ctx, until := tenancy.WithOrg(t.Context(), a.f.OrgID), time.Now().Add(time.Hour)
	found, err := store.Find(ctx, a.f.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{own.sid}})
	require.NoError(t, err)
	o := found[0].Objects[0]
	locks := session.NewLocks()
	locks.Add(&configHook{fakeHook{until: until}, store}, on)
	calls := map[string]func() error{
		"config":    func() error { _, err := store.LockConfig(ctx); return err },
		"config of": func() error { _, err := store.LockConfigOf(ctx, o); return err },
		"retain":    func() error { return store.Retain(ctx, o, recordings.ModeGovernance, until) },
		"hold":      func() error { return store.LegalHold(ctx, o, true) },
		"held":      func() error { _, err := store.LegalHoldOf(ctx, o); return err },
		"job": func() error {
			return session.WorkRecordingLockAttempt(t.Context(), a.pool, p, locks, a.f.OrgID, own.sid, 1)
		},
	}
	ofA.Intercept = backSoon
	for name, call := range calls {
		err := call()
		require.ErrorContains(t, err, "not an S3 answer", name)
		assert.NotErrorIs(t, err, recordings.ErrLockUnsupported, name)
	}
	assert.Nil(t, own.lockedUntil(t))
	ofA.Intercept = nil
	for name, call := range calls {
		require.NoError(t, call(), name)
	}
	assert.NotNil(t, own.lockedUntil(t))
}
