package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestOwnStorageFollowsPlan: the storage of new recordings follows the settings
// and the plan of each organization; without a source of plans an own bucket is
// allowed. A question that ends early is an error, not the other storage.
func TestOwnStorageFollowsPlan(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a, b := dbtest.Org(t, s.pool), dbtest.Org(t, s.pool)
	current := func(org uuid.UUID) string {
		t.Helper()
		kind, err := s.d.Stores.Current(t.Context(), org)
		require.NoError(t, err)
		return kind
	}
	assert.Equal(t, "fs", current(a), "no settings")
	for _, org := range []uuid.UUID{a, b} {
		_, err := s.sys.Exec(t.Context(), `INSERT INTO org_storage (org_id, endpoint, bucket, access_key, secret_ciphertext, secret_key_id, verified_at)
			VALUES ($1, 'https://s3.example.test', 'bucket', 'AK', '\x01', 'org:00000000', now())`, org)
		require.NoError(t, err)
	}
	assert.Regexp(t, "^org:[0-9a-f]{32}$", current(a), "no source of plans")

	src := newPlanSource()
	src.set(a, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitOwnStorage: 0}})
	src.set(b, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitOwnStorage: 1}})
	require.NoError(t, s.d.Plans.SetSource(src))
	s.d.Plans.InvalidateAll()
	assert.Equal(t, "fs", current(a))
	assert.Regexp(t, "^org:", current(b))
	require.EqualError(t, s.d.allowOwnStorage(t.Context(), a), "plan limit reached: own_storage")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := s.d.allowOwnStorage(ctx, b)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, sdk.ErrLimitReached)
}
