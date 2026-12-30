package session_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk/recordings"
)

const otherOrg = "recordings: object of another organization"

// TestModuleStoreRoutesByRecording: a module locks and holds an object in the
// store of its recording, and reads the lock configuration of that store, for the
// organization of the context alone: that of the caller, of the job or of
// Host.WithOrg. An object of B in the context of A, a call without an organization
// and two that differ are refused without a request to any bucket; so is an object
// that the recording does not have. A request has a limit and no shared connection
// waits for it.
func TestModuleStoreRoutesByRecording(t *testing.T) {
	a, b, p, ofA, ofB := twoBuckets(t)
	ofA.LockXML = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
	own, inB, inFS := a.old(t, p, bucketA, 1, "1 day"), b.old(t, p, bucketB, 1, "1 day"), a.old(t, p, "fs", 0, "1 day")
	store, until := a.rec.ModuleStore(), time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	objects := func(e recEnv) []recordings.Object {
		found, err := store.Find(t.Context(), e.f.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{e.sid}})
		require.NoError(t, err)
		require.Len(t, found, 1)
		return found[0].Objects
	}
	mine, ofOther, plain := objects(own), objects(inB), objects(inFS)
	inA, bare := tenancy.WithOrg(t.Context(), a.f.OrgID), t.Context()
	byCaller := principal.With(bare, a.f.Principal(a.f.OwnerID))
	calls := map[string]func(ctx context.Context, o recordings.Object) error{
		"retain": func(ctx context.Context, o recordings.Object) error {
			return store.Retain(ctx, o, recordings.ModeGovernance, until)
		},
		"hold": func(ctx context.Context, o recordings.Object) error { return store.LegalHold(ctx, o, true) },
		"held": func(ctx context.Context, o recordings.Object) error {
			_, err := store.LegalHoldOf(ctx, o)
			return err
		},
		"config": func(ctx context.Context, o recordings.Object) error {
			_, err := store.LockConfigOf(ctx, o)
			return err
		},
	}
	ofA.Intercept = func(http.ResponseWriter, *http.Request) bool {
		assert.Zero(t, a.pool.Stat().AcquiredConns(), "no shared connection waits for a bucket")
		return false
	}
	p.deadline = nil
	for _, ctx := range []context.Context{inA, byCaller, tenancy.WithOrg(byCaller, a.f.OrgID)} {
		for _, o := range mine {
			for name, call := range calls {
				require.NoError(t, call(ctx, o), name)
			}
			v := ofA.Find(o.Key, o.Version)
			assert.True(t, v.Hold)
			assert.True(t, until.Equal(v.Until))
			v.Hold, v.Until = false, time.Time{}
		}
	}
	assert.Len(t, p.deadline, 3*2*4)
	assert.NotContains(t, p.deadline, false)

	requests := len(ofA.Lines()) + len(ofB.Lines())
	wrongVersion, wrongName := mine[0], mine[1]
	wrongVersion.Version = ""
	wrongChunk := recordings.Object{Key: p.own[a.f.OrgID].Key(a.f.OrgID, own.sid, 1)} // as an upload that rolled back leaves it
	wrongName.Key += "x"
	wrongManifest := recordings.Object{Key: mine[1].Key, Version: mine[0].Version}
	noPrefix, noSession := recordings.Object{Key: mine[0].Key[len("pre/"):], Version: mine[0].Version}, mine[0]
	noSession.Key = p.own[a.f.OrgID].Key(a.f.OrgID, uuid.New(), 0)
	noOrg := recordings.Object{Key: p.own[a.f.OrgID].Key(uuid.Nil, own.sid, 0)}
	for name, call := range calls {
		require.EqualError(t, call(bare, noOrg), otherOrg, name)
		for _, ctx := range []context.Context{bare, tenancy.WithOrg(bare, b.f.OrgID), tenancy.WithOrg(byCaller, b.f.OrgID),
			principal.With(inA, b.f.Principal(b.f.OwnerID))} {
			require.EqualError(t, call(ctx, mine[0]), otherOrg, name)
		}
		require.EqualError(t, call(inA, ofOther[0]), otherOrg, name)
		for _, key := range []string{"", "k", "a/b", "manifest.json", "//" + a.f.OrgID.String()} {
			require.EqualError(t, call(inA, recordings.Object{Key: key}), otherOrg, "%s of %q", name, key)
		}
		for _, o := range []recordings.Object{wrongVersion, wrongManifest, wrongChunk, wrongName, noPrefix, noSession} {
			require.EqualError(t, call(inA, o), "recordings: not an object of a recording", "%s of %v", name, o)
		}
		require.ErrorIs(t, call(inA, plain[0]), recordings.ErrLockUnsupported, "the file system")
	}
	bucket := p.own[a.f.OrgID]
	delete(p.own, a.f.OrgID)
	for name, call := range calls {
		require.ErrorIs(t, call(inA, mine[0]), apperr.ErrUnavailable, name)
	}
	p.own[a.f.OrgID] = bucket
	assert.Equal(t, requests, len(ofA.Lines())+len(ofB.Lines()), "no request to a bucket")
	assert.False(t, ofB.Find(ofOther[0].Key, ofOther[0].Version).Hold)
	require.NoError(t, calls["hold"](tenancy.WithOrg(bare, b.f.OrgID), ofOther[0]), "positive control: B itself")
	assert.True(t, ofB.Find(ofOther[0].Key, ofOther[0].Version).Hold)
}

// TestModuleStoreLockConfig: the answer is that of the store new recordings of
// the organization go to; without an organization, that of the installation.
// Settings that cannot be read are an error, never the answer of another store.
func TestModuleStoreLockConfig(t *testing.T) {
	a, b, p, ofA, _ := twoBuckets(t)
	ofA.LockXML = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
	store, bare := a.rec.ModuleStore(), t.Context()
	inA, inB := tenancy.WithOrg(bare, a.f.OrgID), tenancy.WithOrg(bare, b.f.OrgID)
	enabled := func(ctx context.Context) bool {
		t.Helper()
		c, err := store.LockConfig(ctx)
		require.NoError(t, err)
		return c.Enabled
	}
	p.deadline = nil
	assert.True(t, enabled(inA))
	assert.True(t, enabled(principal.With(bare, a.f.Principal(a.f.AdminID))))
	assert.False(t, enabled(inB))
	assert.Equal(t, []bool{true, true, true, true, true}, p.deadline, "a bucket that can lock is also asked for a legal hold")
	_, err := store.LockConfig(bare)
	require.ErrorIs(t, err, recordings.ErrLockUnsupported, "the file system of the installation")
	_, err = store.LockConfig(principal.With(inA, b.f.Principal(b.f.OwnerID)))
	require.EqualError(t, err, otherOrg)
	p.failing, p.fail = "Current", errors.New("settings")
	_, err = store.LockConfig(inA)
	require.EqualError(t, err, "settings")
	p.failing = ""
	delete(p.own, a.f.OrgID)
	_, err = store.LockConfig(inA)
	require.ErrorIs(t, err, recordings.ErrLockUnsupported, "A records to the installation again")
	assert.Equal(t, "fs", store.Kind())
}

// TestModuleStoreLockConfigOf: the answer is that of the bucket the recording of
// the object lies in, whatever bucket new recordings of the organization go to:
// after the own bucket was removed or replaced it is an error, not the answer of
// another store, and none is asked. B keeps its bucket all the time.
func TestModuleStoreLockConfigOf(t *testing.T) {
	const locks = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
	a, b, p, ofA, ofB := twoBuckets(t)
	ofA.LockXML = locks
	own, plain, inB := a.old(t, p, bucketA, 1, "1 day"), a.old(t, p, "fs", 1, "1 day"), b.old(t, p, bucketB, 1, "1 day")
	store := a.rec.ModuleStore()
	of := func(e recEnv) (recordings.LockConfig, error) {
		t.Helper()
		ctx := tenancy.WithOrg(t.Context(), e.f.OrgID)
		found, err := store.Find(ctx, e.f.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{e.sid}})
		require.NoError(t, err)
		require.Len(t, found, 1)
		return store.LockConfigOf(ctx, found[0].Objects[0])
	}
	current := func() (recordings.LockConfig, error) {
		return store.LockConfig(tenancy.WithOrg(t.Context(), a.f.OrgID))
	}
	c, err := of(own)
	require.NoError(t, err)
	assert.True(t, c.Enabled)
	c, err = of(inB)
	require.NoError(t, err)
	assert.False(t, c.Enabled, "the bucket of B has no Object Lock")
	_, err = of(plain)
	require.ErrorIs(t, err, recordings.ErrLockUnsupported, "the file system, although new recordings of A go to a bucket that locks")

	requests := len(ofA.Lines())
	bucket := p.own[a.f.OrgID]
	delete(p.own, a.f.OrgID)
	_, err = current()
	require.ErrorIs(t, err, recordings.ErrLockUnsupported, "control: new recordings go to the file system")
	_, err = of(own)
	require.ErrorIs(t, err, apperr.ErrUnavailable, "removed")
	require.NotErrorIs(t, err, recordings.ErrLockUnsupported)

	other, ofOther := fakeBucket(t, bucketB)
	p.own[a.f.OrgID] = other
	c, err = current()
	require.NoError(t, err)
	require.False(t, c.Enabled, "control: new recordings go to a bucket without Object Lock")
	inOther := len(ofOther.Lines())
	_, err = of(own)
	require.ErrorIs(t, err, apperr.ErrUnavailable, "replaced")
	assert.Len(t, ofOther.Lines(), inOther, "the other bucket is not asked")
	assert.Len(t, ofA.Lines(), requests, "nor the first one")

	p.own[a.f.OrgID] = bucket
	c, err = of(own)
	require.NoError(t, err)
	assert.True(t, c.Enabled, "the bucket is back")
	ofB.LockXML = locks
	c, err = of(inB)
	require.NoError(t, err)
	assert.True(t, c.Enabled)
}
