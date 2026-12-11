package secrets

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/secrets"
)

// Refetch asks a Retryable provider with the rejected value, fetches an
// unpinned ref of another provider again, and returns a pinned ref's
// rejected value without a call; the metric counts new, same and error.
func TestRefetch(t *testing.T) {
	r := newKindResolver(licensed, snapshotStore("r", "rot"), snapshotStore("pl", "plain"))
	old := []byte("old")

	rotKind.set("p", "new", nil)
	v, f, err := r.Refetch(t.Context(), "rot://r/p", old, nil)
	require.NoError(t, err)
	assert.Equal(t, "new", string(v))
	assert.Equal(t, Fetch{Store: "r", Path: "p", Refetch: true}, f)
	fetches, _, rejected := rotKind.calls()
	assert.Equal(t, []string{"old"}, rejected)
	assert.Empty(t, fetches, "a Retryable provider gets no Fetch")

	v, f, err = r.Refetch(t.Context(), "plain://pl/p", old, nil)
	require.NoError(t, err)
	assert.Equal(t, "v:p", string(v))
	assert.True(t, f.Refetch)
	plainFetches, _, _ := plainKind.calls()
	assert.Len(t, plainFetches, 1, "an unpinned ref is fetched again")

	v, f, err = r.Refetch(t.Context(), "plain://pl/p?version=7", old, nil)
	require.NoError(t, err)
	assert.Equal(t, "old", string(v))
	assert.Equal(t, Fetch{Store: "pl", Path: "p", VersionID: "7", Refetch: true}, f)
	plainFetches, _, _ = plainKind.calls()
	assert.Len(t, plainFetches, 1, "a pinned ref is never read again")

	_, _, rejected = rotKind.calls()
	v, f, err = r.Refetch(t.Context(), "rot://r/p?version=v1", old, nil)
	require.NoError(t, err)
	assert.Equal(t, "old", string(v), "a pinned ref of a Retryable provider is not read again either")
	assert.True(t, f.Refetch)
	_, _, again := rotKind.calls()
	assert.Equal(t, rejected, again, "no Refetch call")

	rotKind.set("p", "", errStore) // no sentinel: never passed on
	v, f, err = r.Refetch(t.Context(), "rot://r/p", old, nil)
	require.ErrorIs(t, err, secrets.ErrUnavailable)
	assert.NotContains(t, err.Error(), errStore.Error())
	assert.Nil(t, v)
	assert.Equal(t, Fetch{Store: "r", Path: "p", Refetch: true, Error: "credential store unavailable"}, f)

	out := scrape(t, r.reg)
	for res, n := range map[string]int{"new": 2, "same": 2, "error": 1} {
		assert.Contains(t, out, fmt.Sprintf(`werbot_gateway_secret_refetches_total{result=%q} %d`, res, n))
	}
	assert.Contains(t, out, `werbot_gateway_secret_fetches_total{result="ok"} 0`, "a refetch is not a fetch")
}

// A provider call that hangs ends after FetchTimeout, a refetch after
// RefetchTimeout, as unavailable.
func TestFetchTimeouts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newKindResolver(licensed, snapshotStore("pl", "plain"), snapshotStore("main", "batch"))
		plainKind.setBlock()
		batchKind.setBlock()
		for _, call := range []struct {
			name string
			run  func() error
			want time.Duration
		}{
			{"fetch", func() error { _, _, err := r.Resolve(t.Context(), "plain://pl/p", nil); return err }, secrets.FetchTimeout},
			{"batch", func() error {
				_, _, err := r.ResolveAll(t.Context(), []string{"batch://main/a", "batch://main/b"}, nil)
				return err
			}, secrets.FetchTimeout},
			{"refetch", func() error { _, _, err := r.Refetch(t.Context(), "plain://pl/p", []byte("old"), nil); return err }, secrets.RefetchTimeout},
		} {
			start := time.Now()
			require.ErrorIs(t, call.run(), secrets.ErrUnavailable, call.name)
			assert.Equal(t, call.want, time.Since(start), call.name)
		}
	})
}
