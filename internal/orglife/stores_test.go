package orglife

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/sdk"
)

// TestStoresFor: a recording is looked for only in the storage and the layout
// its row names. The own bucket of A holds the objects of A under its prefix, B
// has none; a storage that is not set, or whose secret cannot be opened, is an
// error and never the storage of the installation.
func TestStoresFor(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	ctx, session := t.Context(), uuid.New()
	key := func(org uuid.UUID, kind string, enc int16) string {
		t.Helper()
		s, err := r.stores.For(ctx, org, kind, enc)
		require.NoError(t, err)
		return s.Key(org, session, 1)
	}
	tail := r.a.ID.String() + "/" + session.String() + "/00000001.gz"
	assert.Equal(t, tail, key(r.a.ID, "fs", 0))
	assert.Equal(t, "orgs/"+tail, key(r.a.ID, "fs", 1))
	in := r.fake.settings()
	in.Prefix = "rec/x/"
	place := in.place()
	for _, kind := range []string{place, "org", "s3", ""} {
		s, err := r.stores.For(ctx, r.a.ID, kind, 1)
		require.ErrorIs(t, err, apperr.ErrUnavailable, kind)
		assert.Nil(t, s, kind)
	}
	_, err := r.stores.For(ctx, uuid.Nil, place, 1)
	require.Error(t, err, "an own bucket without an organization")

	r.set(t, r.a, in)
	assert.Equal(t, "rec/x/"+tail, key(r.a.ID, place, 1))
	assert.Equal(t, tail, key(r.a.ID, "fs", 0), "a recording stays where it began")
	s, err := r.stores.For(ctx, r.a.ID, place, 1)
	require.NoError(t, err)
	_, err = s.Put(ctx, r.a.ID, session, 1, []byte("chunk"))
	require.NoError(t, err)
	assert.Equal(t, 1, r.fake.Count("rec/x/"+tail))
	_, err = r.stores.For(ctx, r.b.ID, place, 1)
	require.ErrorIs(t, err, apperr.ErrUnavailable, "B has no own bucket")

	r.exec(t, "UPDATE org_storage SET secret_ciphertext = '\\x01', updated_at = now() WHERE org_id = $1", r.a.ID)
	_, err = r.stores.For(ctx, r.a.ID, place, 1)
	require.Error(t, err, "the secret does not open")
	r.exec(t, "UPDATE org_storage SET secret_key_id = 'org:00000000', updated_at = now() + interval '1 s' WHERE org_id = $1", r.a.ID)
	_, err = r.stores.For(ctx, r.a.ID, place, 1)
	require.ErrorIs(t, err, secretbox.ErrUnknownKey)
	r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
	_, err = r.replica(t).For(ctx, r.a.ID, place, 1)
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	assert.Zero(t, one[int](t, r.rig, "SELECT count(*) FROM org_key WHERE org_id = $1", r.a.ID), "no new key")
	assert.Equal(t, tail, key(r.a.ID, "fs", 0))
}

// TestStoresNeedClient: without the client that refuses private addresses there
// is no server.
func TestStoresNeedClient(t *testing.T) {
	t.Parallel()
	assert.Panics(t, func() { NewStores(nil, nil, "fs", nil, nil) })
}

// TestStoresCurrent: new recordings go to the own bucket once it is set, those of
// B stay with the installation; the plan is asked only for an own bucket.
func TestStoresCurrent(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	current := func(org uuid.UUID) string {
		t.Helper()
		kind, err := r.stores.Current(t.Context(), org)
		require.NoError(t, err)
		return kind
	}
	assert.Equal(t, "fs", current(r.a.ID))
	assert.Equal(t, "fs", current(uuid.Nil))
	assert.Zero(t, r.asked)
	r.set(t, r.a, r.fake.settings())
	assert.Equal(t, r.fake.settings().place(), current(r.a.ID))
	assert.Equal(t, "fs", current(r.b.ID))
	assert.Equal(t, 2, r.asked, "Set and Current of A")
}

// TestStoreIgnoresOwnStorageOnDowngrade: a plan without an own bucket sends new
// recordings to the installation; the settings stay and old recordings are read
// from the own bucket.
func TestStoreIgnoresOwnStorageOnDowngrade(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	r.set(t, r.a, r.fake.settings())
	row := r.row(t, r.a.ID)
	r.allow = func(context.Context, uuid.UUID) error { return sdk.ErrLimitReached }
	kind, err := r.stores.Current(t.Context(), r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, "fs", kind)
	s, err := r.stores.For(t.Context(), r.a.ID, r.fake.settings().place(), 1)
	require.NoError(t, err)
	_, err = s.Put(t.Context(), r.a.ID, uuid.New(), 0, []byte("goes on"))
	require.NoError(t, err)
	assert.Equal(t, row, r.row(t, r.a.ID))
	r.allow = nil
	kind, err = r.stores.Current(t.Context(), r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, r.fake.settings().place(), kind, "control: with the plan back")
}

// TestStoreOwnStorageCheckError: while the plan or the settings cannot be read,
// nobody learns a storage: a chunk does not go to the installation instead.
func TestStoreOwnStorageCheckError(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	r.set(t, r.a, r.fake.settings())
	errPlan := errors.New("no answer")
	r.allow = func(context.Context, uuid.UUID) error { return errPlan }
	kind, err := r.stores.Current(t.Context(), r.a.ID)
	require.ErrorIs(t, err, errPlan)
	assert.Empty(t, kind)

	r.allow = nil
	r.stores.keys.Close()
	for _, org := range []uuid.UUID{r.a.ID, r.b.ID} {
		kind, err = r.stores.Current(t.Context(), org)
		require.Error(t, err)
		assert.Empty(t, kind)
	}
	s, err := r.stores.For(t.Context(), r.a.ID, r.fake.settings().place(), 1)
	require.Error(t, err)
	assert.Nil(t, s)
}

// TestStoresSeeChangeWithoutNotify: a replica that never heard of a change uses
// the new settings at once and keeps the client while nothing changes.
func TestStoresSeeChangeWithoutNotify(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	other, next := r.replica(t), newOwnFake(t)
	kind := r.fake.settings().place()
	put := func() {
		t.Helper()
		s, err := other.For(t.Context(), r.a.ID, kind, 1)
		require.NoError(t, err)
		_, err = s.Put(t.Context(), r.a.ID, uuid.New(), 0, []byte("x"))
		require.NoError(t, err)
	}
	bucket := func() any {
		t.Helper()
		b, err := other.Bucket(t.Context(), r.a.ID, kind, 1)
		require.NoError(t, err)
		return b
	}
	prefix := r.a.ID.String() + "/"
	r.set(t, r.a, r.fake.settings())
	before := r.fake.Count(prefix)
	put()
	assert.Same(t, bucket(), bucket())
	r.set(t, r.a, next.settings())
	kind = next.settings().place()
	moved := next.Count(prefix)
	put()
	assert.Equal(t, before+1, r.fake.Count(prefix))
	assert.Equal(t, moved+1, next.Count(prefix))
	_, err := r.storage.Delete(owner(t, r.a))
	require.NoError(t, err)
	_, err = other.For(t.Context(), r.a.ID, kind, 1)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
}
