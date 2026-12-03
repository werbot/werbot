package secrets

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/sdk/secrets"
)

func TestUpdateForgetsRemovedStores(t *testing.T) {
	fake.serve("s3cret", nil, nil)
	res, other := uuid.New(), uuid.New()
	a, b := snapshotStore("a", "fake", res), snapshotStore("b", "fake", res, other)
	plain := snapshotStore("c", "bare", res)
	r, _ := newResolver(a, b, plain)
	assert.Equal(t, []string{"a", "b", "c"}, r.StoresOf(res))
	assert.Equal(t, []string{"b"}, r.StoresOf(other))
	assert.Empty(t, r.StoresOf(uuid.New()))

	r.Update([]*gatewayv1.SecretStore{b})
	_, _, forgotten := fake.calls()
	assert.Equal(t, []uuid.UUID{uuid.MustParse(a.Id)}, forgotten, "only the removed store is forgotten; bare has no Forget")
	assert.Equal(t, []string{"b"}, r.StoresOf(res))
	_, _, err := r.Resolve(t.Context(), "vault://a/s/p#k", nil)
	require.ErrorIs(t, err, secrets.ErrNotFound)

	// same name, new id: the store was deleted and created again
	b2 := snapshotStore("b", "fake", res)
	r.Update([]*gatewayv1.SecretStore{b2})
	_, _, forgotten = fake.calls()
	assert.Equal(t, []uuid.UUID{uuid.MustParse(a.Id), uuid.MustParse(b.Id)}, forgotten)
	assert.Equal(t, []string{"b"}, r.StoresOf(res))

	r.Update(nil)
	_, _, forgotten = fake.calls()
	assert.Equal(t, []uuid.UUID{uuid.MustParse(a.Id), uuid.MustParse(b.Id), uuid.MustParse(b2.Id)}, forgotten)
	assert.Empty(t, r.StoresOf(res))
	assert.Empty(t, r.StoresOf(other))
}

// TestUpdateRenameKeepsStore: a store keeps its id across a rename, so its
// provider entry (token) is not forgotten.
func TestUpdateRenameKeepsStore(t *testing.T) {
	fake.serve("s3cret", nil, nil)
	st := snapshotStore("old", "fake")
	r, _ := newResolver(st)
	renamed := snapshotStore("new", "fake")
	renamed.Id = st.Id
	r.Update([]*gatewayv1.SecretStore{renamed})

	_, _, forgotten := fake.calls()
	assert.Empty(t, forgotten)
	_, _, err := r.Resolve(t.Context(), "vault://new/s/p#k", nil)
	require.NoError(t, err)
	_, _, err = r.Resolve(t.Context(), "vault://old/s/p#k", nil)
	require.ErrorIs(t, err, secrets.ErrNotFound)
}

// TestUpdateDuringCallForgets: a snapshot that removes a store while a Fetch
// or Ping on it is in flight forgets it again once the call returns, because
// the provider may have rebuilt the entry after the first Forget.
func TestUpdateDuringCallForgets(t *testing.T) {
	for _, call := range []string{"fetch", "ping"} {
		t.Run(call, func(t *testing.T) {
			fake.serve("s3cret", nil, nil)
			st := snapshotStore("main", "fake")
			id := uuid.MustParse(st.Id)
			r, _ := newResolver(st)
			var during []uuid.UUID
			fake.mu.Lock()
			fake.during = func() {
				r.Update(nil)
				_, _, during = fake.calls()
			}
			fake.mu.Unlock()

			if call == "fetch" {
				_, _, err := r.Resolve(t.Context(), "vault://main/s/p#k", nil)
				require.NoError(t, err, "the in-flight result is still returned")
			} else {
				require.NoError(t, r.Ping(t.Context(), "main"))
			}
			_, _, forgotten := fake.calls()
			assert.Equal(t, []uuid.UUID{id}, during, "Update forgets at once")
			assert.Equal(t, []uuid.UUID{id, id}, forgotten, "forgotten again after the call")
		})
	}
}

func TestUpdateSkipsBadStoreID(t *testing.T) {
	fake.serve("s3cret", nil, nil)
	res := uuid.New()
	st := snapshotStore("main", "fake", res)
	st.Id = "not-a-uuid"
	r, _ := newResolver(st)
	assert.Empty(t, r.StoresOf(res))
	_, _, err := r.Resolve(t.Context(), "vault://main/s/p#k", nil)
	require.ErrorIs(t, err, secrets.ErrNotFound)
}
