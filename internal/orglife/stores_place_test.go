package orglife

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestStoragePlace: the place names the endpoint, the bucket and the prefix and
// nothing else. Recordings carry it, so its value for the same settings must
// never change.
func TestStoragePlace(t *testing.T) {
	t.Parallel()
	in := StorageSettings{Endpoint: "https://s3.example.test", Bucket: "bucket", Prefix: "rec/", Region: "us-east-1", AccessKey: "AK"}
	assert.Equal(t, "org:7ba09a0bb71eec6d0e8d947cf9610892", in.place())
	same := in
	same.Region, same.AccessKey = "eu-1", "AKNEW"
	assert.Equal(t, in.place(), same.place())
	for name, tt := range map[string]struct{ a, b StorageSettings }{
		"bucket and prefix": {StorageSettings{Endpoint: "https://s3.test", Bucket: "abc", Prefix: "d/"},
			StorageSettings{Endpoint: "https://s3.test", Bucket: "ab", Prefix: "cd/"}},
		"endpoint and bucket": {StorageSettings{Endpoint: "https://s3.test", Bucket: "abc", Prefix: "d/"},
			StorageSettings{Endpoint: "https://s3.testa", Bucket: "bc", Prefix: "d/"}},
	} {
		require.Equal(t, tt.a.Endpoint+tt.a.Bucket+tt.a.Prefix, tt.b.Endpoint+tt.b.Bucket+tt.b.Prefix, name)
		assert.NotEqual(t, tt.a.place(), tt.b.place(), name)
	}
}

// TestStoresRefuseAnotherPlace: a recording belongs to the bucket it began in.
// While other settings are in force, or none, nobody gets a bucket for it, so
// nothing of it is written, read or deleted in the wrong one, on any server. A
// new region or key opens the same bucket. B has the first bucket too and is
// not touched.
func TestStoresRefuseAnotherPlace(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	ctx, session, next := t.Context(), uuid.New(), newOwnFake(t)
	first, second := r.fake.settings(), next.settings()
	r.set(t, r.b, first)
	ofB := r.row(t, r.b.ID)
	r.set(t, r.a, first)
	kind, err := r.stores.Current(ctx, r.a.ID)
	require.NoError(t, err)
	seq := 0
	put := func() {
		t.Helper()
		s, err := r.stores.For(ctx, r.a.ID, kind, 1)
		require.NoError(t, err)
		_, err = s.Put(ctx, r.a.ID, session, seq, []byte("chunk"))
		require.NoError(t, err)
		seq++
	}
	put()
	first.Region, first.AccessKey = "eu-1", "AKNEW"
	r.set(t, r.a, first)
	put()

	other := r.replica(t)
	refused := func(when string) {
		t.Helper()
		seen := len(r.fake.lines()) + len(next.lines())
		for _, s := range []*Stores{r.stores, other} {
			store, err := s.For(ctx, r.a.ID, kind, 1)
			require.ErrorIs(t, err, apperr.ErrUnavailable, when)
			assert.Nil(t, store, when)
			bucket, err := s.Bucket(ctx, r.a.ID, kind, 1)
			require.ErrorIs(t, err, apperr.ErrUnavailable, when)
			assert.Nil(t, bucket, when)
			assert.Equal(t, seen, len(r.fake.lines())+len(next.lines()), when)
		}
	}
	prefixed := first
	prefixed.Prefix = "x/"
	for when, in := range map[string]StorageSettings{"another endpoint": second, "another prefix": prefixed} {
		r.set(t, r.a, in) // between Current and For
		refused(when)
		now, err := r.stores.Current(ctx, r.a.ID)
		require.NoError(t, err)
		assert.NotEqual(t, kind, now, when)
		_, err = r.stores.For(ctx, r.a.ID, now, 1)
		require.NoError(t, err, "control: a new recording goes to %s", when)
	}
	_, err = r.storage.Delete(owner(t, r.a))
	require.NoError(t, err)
	refused("no settings")
	assert.Zero(t, next.Count(r.a.ID.String()+"/"+session.String()))
	assert.Equal(t, seq, r.fake.Count(r.a.ID.String()+"/"+session.String()))

	r.set(t, r.a, first)
	put()
	assert.Equal(t, 3, r.fake.Count(r.a.ID.String()+"/"+session.String()))
	assert.Equal(t, ofB, r.row(t, r.b.ID))
	assert.Zero(t, r.fake.Count(r.b.ID.String()+"/"))
}
