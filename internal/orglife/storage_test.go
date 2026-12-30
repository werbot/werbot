package orglife

import (
	"context"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// TestSetStorageLimit: a plan without an own bucket refuses the settings before
// anything is asked of the bucket; stored ones can still be removed.
func TestSetStorageLimit(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	r.set(t, r.a, r.fake.settings())
	row, seen := r.row(t, r.a.ID), len(r.fake.lines())
	limit := fmt.Errorf("%w: own_storage", sdk.ErrLimitReached)
	r.allow = func(_ context.Context, orgID uuid.UUID) error {
		if orgID == r.a.ID {
			return limit
		}
		return nil
	}
	_, err := r.storage.Set(owner(t, r.a), r.fake.settings(), testSecret)
	require.ErrorIs(t, err, limit)
	assert.Equal(t, row, r.row(t, r.a.ID))
	assert.Len(t, r.fake.lines(), seen)
	r.set(t, r.b, r.fake.settings())
	_, err = r.storage.Delete(owner(t, r.a))
	require.NoError(t, err)
	assert.Empty(t, r.row(t, r.a.ID))
	assert.NotEmpty(t, r.row(t, r.b.ID))
}

// TestSetStorageKeepsSecretOnlyForSameBucket: without a new secret the stored one
// is used for another prefix or region; it is never sent to another endpoint,
// bucket or access key.
func TestSetStorageKeepsSecretOnlyForSameBucket(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	r.set(t, r.a, r.fake.settings())
	in := r.fake.settings()
	in.Prefix, in.Region = "new/", "eu-1"
	_, err := r.storage.Set(owner(t, r.a), in, "")
	require.NoError(t, err)
	stored, err := r.stores.settings(t.Context(), r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, "new/", stored.Prefix)
	secret, err := r.stores.keys.Open(t.Context(), r.a.ID, stored.secret, stored.keyID)
	require.NoError(t, err)
	assert.Equal(t, testSecret, string(secret))

	next, row, seen := newOwnFake(t), r.row(t, r.a.ID), len(r.fake.lines())
	for name, change := range map[string]func(*StorageSettings){
		"endpoint":   func(s *StorageSettings) { s.Endpoint = next.url },
		"bucket":     func(s *StorageSettings) { s.Bucket = "another" },
		"access key": func(s *StorageSettings) { s.AccessKey = "AKOTHER" },
	} {
		other := in
		change(&other)
		_, err := r.storage.Set(owner(t, r.a), other, "")
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	_, err = r.storage.Set(owner(t, r.b), in, "")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "B has no secret")
	r.exec(t, "UPDATE org_storage SET secret_ciphertext = '\\x01' WHERE org_id = $1", r.a.ID)
	_, err = r.storage.Set(owner(t, r.a), in, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Empty(t, next.lines())
	assert.Len(t, r.fake.lines(), seen)
	assert.NotEqual(t, row, r.row(t, r.a.ID), "only the test changed it")
	r.set(t, r.a, in)
}

// TestStorageChangeCountsRecordings: the answers count the recordings of the
// organization that lie in the bucket they speak of: the one that is set, the one
// that was changed or removed; without settings every own one. A change that
// leaves the objects where they are says 0. B is not counted, in the same bucket.
func TestStorageChangeCountsRecordings(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	left := func(tn dbtest.Tenant) int64 {
		t.Helper()
		_, n, err := r.storage.Get(owner(t, tn))
		require.NoError(t, err)
		return n
	}
	first := r.fake.settings()
	second := first
	second.Prefix = "new/"
	for tn, counts := range map[dbtest.Tenant][3]int{r.a: {2, 3, 1}, r.b: {4, 5, 1}} {
		for i, kind := range []string{first.place(), second.place(), "fs"} {
			for range counts[i] {
				r.recording(t, tn, kind)
			}
		}
	}
	assert.Zero(t, r.set(t, r.b, first).Left, "nothing was set before")
	ofB, recordings := r.row(t, r.b.ID), "SELECT string_agg(r::text, ' ' ORDER BY session_id) FROM recording r"
	before := one[string](t, r.rig, recordings)

	assert.EqualValues(t, 5, left(r.a), "none is set: all own ones")
	assert.Zero(t, r.set(t, r.a, first).Left, "nothing was set before")
	assert.EqualValues(t, 2, left(r.a))
	first.Region, first.AccessKey = "eu-1", "AKNEW"
	assert.Zero(t, r.set(t, r.a, first).Left, "the same bucket")
	assert.EqualValues(t, 2, r.set(t, r.a, second).Left, "those of the first bucket")
	assert.EqualValues(t, 3, left(r.a))
	assert.EqualValues(t, 3, r.set(t, r.a, first).Left, "those of the second one")
	assert.EqualValues(t, 2, r.set(t, r.a, second).Left)

	objects := r.fake.Count("")
	n, err := r.storage.Delete(owner(t, r.a))
	require.NoError(t, err)
	assert.EqualValues(t, 3, n)
	assert.Equal(t, objects, r.fake.Count(""), "no object is touched")
	assert.Equal(t, fmt.Sprintf(`org_storage.delete org_storage {"bucket": %q, "prefix": "new/", "region": "us-east-1", "endpoint": %q}`, second.Bucket, second.Endpoint),
		r.events(t, r.a.ID)[5])
	assert.EqualValues(t, 5, left(r.a), "they wait for their buckets")
	_, err = r.storage.Delete(owner(t, r.a))
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Equal(t, ofB, r.row(t, r.b.ID))
	assert.EqualValues(t, 4, left(r.b))
	assert.Equal(t, before, one[string](t, r.rig, recordings))
}

// TestStorageDeleteDropsClient: the server that removes the settings forgets the
// client, which has the secret; another one does with its next recording or chunk.
// B keeps its client.
func TestStorageDeleteDropsClient(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	byCurrent, byChunk := r.replica(t), r.replica(t)
	for _, tn := range []dbtest.Tenant{r.a, r.b} {
		r.set(t, tn, r.fake.settings())
		for _, s := range []*Stores{r.stores, byCurrent, byChunk} {
			_, err := s.For(t.Context(), tn.ID, r.fake.settings().place(), 1)
			require.NoError(t, err)
			require.NotNil(t, s.own[tn.ID].bucket, "control")
		}
	}
	_, err := r.storage.Delete(owner(t, r.a))
	require.NoError(t, err)
	assert.Nil(t, r.stores.own[r.a.ID].bucket)
	_, err = byCurrent.Current(t.Context(), r.a.ID)
	require.NoError(t, err)
	assert.Nil(t, byCurrent.own[r.a.ID].bucket)
	_, err = byChunk.For(t.Context(), r.a.ID, r.fake.settings().place(), 1)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.Nil(t, byChunk.own[r.a.ID].bucket)
	for _, s := range []*Stores{r.stores, byCurrent, byChunk} {
		assert.NotNil(t, s.own[r.b.ID].bucket)
	}
}

// TestStorageRoles: owners and admins read the settings, only owners change them.
func TestStorageRoles(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	h := NewStorageHandler(r.storage)
	r.set(t, r.a, r.fake.settings())
	row, seen := r.row(t, r.a.ID), len(r.fake.lines())
	calls := func(ctx context.Context) (codes [3]connect.Code) {
		_, get := h.GetStorage(ctx, nil)
		_, set := h.SetStorage(ctx, setRequest(r.fake.settings(), testSecret))
		_, del := h.DeleteStorage(ctx, nil)
		for i, err := range []error{get, set, del} {
			if err != nil {
				codes[i] = connect.CodeOf(err)
			}
		}
		return codes
	}
	const denied = connect.CodePermissionDenied
	assert.Equal(t, [3]connect.Code{0, denied, denied}, calls(as(t, r.a, principal.RoleAdmin)))
	assert.Equal(t, [3]connect.Code{denied, denied, denied}, calls(as(t, r.a, principal.RoleMember)))
	assert.Equal(t, [3]connect.Code{connect.CodeUnauthenticated, connect.CodeUnauthenticated, connect.CodeUnauthenticated}, calls(t.Context()))
	assert.Equal(t, row, r.row(t, r.a.ID))
	assert.Len(t, r.fake.lines(), seen)
	assert.Equal(t, [3]connect.Code{}, calls(owner(t, r.a)), "control")
}
