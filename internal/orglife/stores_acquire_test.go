package orglife

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// upload stores a chunk of org in the own bucket in as the ingest does.
func (r *storesRig) upload(t *testing.T, org uuid.UUID, in StorageSettings) error {
	release, err := r.stores.Acquire(t.Context(), org)
	if err != nil {
		return err
	}
	defer release()
	s, err := r.stores.For(t.Context(), org, in.place(), 1)
	if err != nil {
		return err
	}
	_, err = s.Put(t.Context(), org, uuid.New(), 0, []byte("chunk"))
	return err
}

// TestSlowOwnBucketStaysAlone: the bucket of A answers nothing. A gets no more
// than its four places, and the fifth upload is told so in time; B goes on, and
// no connection of the shared pool is held.
func TestSlowOwnBucketStaysAlone(t *testing.T) {
	// Not parallel: it sets a time limit that load can use up.
	r := newStoresRig(t)
	r.stores.placeWait = 50 * time.Millisecond
	slow := newOwnFake(t)
	r.set(t, r.a, slow.settings())
	r.set(t, r.b, r.fake.settings())
	_, err := r.stores.Current(t.Context(), r.a.ID)
	require.NoError(t, err)
	stop, arrived := make(chan struct{}), make(chan struct{}, uploadPlaces)
	letGo := sync.OnceFunc(func() { close(stop) })
	defer letGo() // the fake waits for its requests when it closes
	slow.Intercept = func(http.ResponseWriter, *http.Request) bool {
		select {
		case arrived <- struct{}{}:
		default: // after stop nobody counts
		}
		<-stop
		return false
	}
	done := make(chan error, uploadPlaces)
	for range uploadPlaces {
		go func() { done <- r.upload(t, r.a.ID, slow.settings()) }()
	}
	for range uploadPlaces {
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("an upload did not reach the bucket of A")
		}
	}
	_, err = r.stores.Acquire(t.Context(), r.a.ID)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.Zero(t, r.pool.Stat().AcquiredConns())
	assert.Zero(t, r.stores.keys.Pool().Stat().AcquiredConns())
	for range 2 * uploadPlaces {
		require.NoError(t, r.upload(t, r.b.ID, r.fake.settings()))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = r.stores.Acquire(ctx, r.a.ID)
	require.ErrorIs(t, err, context.Canceled)

	letGo()
	for range uploadPlaces {
		require.NoError(t, <-done)
	}
	for range 2 * uploadPlaces {
		require.NoError(t, r.upload(t, r.a.ID, slow.settings()), "every place came back")
	}
}

// TestAcquireAsksNothing: Acquire reads no settings and does not depend on the
// database. An organization has places on a server only after that server used
// its own bucket: Current named it for a new recording, or For opened it for one
// that goes on. Once new recordings go to the installation again, because the
// plan or the settings went, the limit is gone too. B is never limited.
func TestAcquireAsksNothing(t *testing.T) {
	// Not parallel: it sets a time limit that load can use up.
	r := newStoresRig(t)
	limited := func(s *Stores, org uuid.UUID) bool {
		t.Helper()
		var err error
		for range uploadPlaces + 1 {
			var release func()
			if release, err = s.Acquire(t.Context(), org); err == nil {
				defer release()
			}
		}
		if err != nil {
			require.ErrorIs(t, err, apperr.ErrUnavailable)
		}
		return err != nil
	}
	current := func(s *Stores, want string) {
		t.Helper()
		kind, err := s.Current(t.Context(), r.a.ID)
		require.NoError(t, err)
		require.Equal(t, want, kind)
	}
	place := r.fake.settings().place()
	r.set(t, r.a, r.fake.settings())
	byCurrent, byChunk, idle := r.replica(t), r.replica(t), r.replica(t)
	for _, s := range []*Stores{byCurrent, byChunk, idle} {
		s.placeWait = 10 * time.Millisecond
		assert.False(t, limited(s, r.a.ID), "it does not know the bucket")
		assert.Empty(t, s.own, "nothing is kept")
	}
	idle.keys.Close()
	assert.False(t, limited(idle, r.a.ID))
	current(byCurrent, place)
	_, err := byChunk.For(t.Context(), r.a.ID, "fs", 1)
	require.NoError(t, err)
	assert.False(t, limited(byChunk, r.a.ID), "a chunk to the installation")
	_, err = byChunk.For(t.Context(), r.a.ID, place, 1)
	require.NoError(t, err)
	for _, s := range []*Stores{byCurrent, byChunk} {
		assert.True(t, limited(s, r.a.ID))
		assert.False(t, limited(s, r.b.ID))
	}

	places := byCurrent.own[r.a.ID].places
	r.allow = func(context.Context, uuid.UUID) error { return sdk.ErrLimitReached }
	current(byCurrent, "fs")
	assert.False(t, limited(byCurrent, r.a.ID), "the plan went")
	_, err = byCurrent.For(t.Context(), r.a.ID, place, 1)
	require.NoError(t, err)
	assert.True(t, limited(byCurrent, r.a.ID), "a recording goes on in the bucket")
	assert.Equal(t, places, byCurrent.own[r.a.ID].places, "uploads from before still count")
	r.allow = nil
	_, err = r.storage.Delete(owner(t, r.a))
	require.NoError(t, err)
	current(byChunk, "fs")
	assert.False(t, limited(byChunk, r.a.ID), "the settings went")
}

// TestAcquireRelease: a place given back twice counts once; without an own bucket
// there is no limit.
func TestAcquireRelease(t *testing.T) {
	// Not parallel: it sets a time limit that load can use up.
	r := newStoresRig(t)
	r.stores.placeWait = 10 * time.Millisecond
	r.set(t, r.a, r.fake.settings())
	_, err := r.stores.Current(t.Context(), r.a.ID)
	require.NoError(t, err)
	first, err := r.stores.Acquire(t.Context(), r.a.ID)
	require.NoError(t, err)
	for range uploadPlaces - 1 {
		_, err := r.stores.Acquire(t.Context(), r.a.ID)
		require.NoError(t, err)
	}
	first()
	first()
	_, err = r.stores.Acquire(t.Context(), r.a.ID)
	require.NoError(t, err)
	_, err = r.stores.Acquire(t.Context(), r.a.ID)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	for range 2 * uploadPlaces {
		_, err := r.stores.Acquire(t.Context(), r.b.ID)
		require.NoError(t, err)
	}
}
