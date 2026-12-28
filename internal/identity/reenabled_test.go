package identity

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReactivateSetsEnabledAt: reactivation records when the member was
// enabled again, in that organization only.
func TestReactivateSetsEnabledAt(t *testing.T) {
	s := newDeprovStand(t)
	enabledAt := func(org, user uuid.UUID) (at *time.Time) {
		t.Helper()
		require.NoError(t, s.pool.QueryRow(context.Background(),
			"SELECT enabled_at FROM membership WHERE org_id = $1 AND user_id = $2", org, user).Scan(&at))
		return at
	}
	reactivate := func() error {
		return s.inTx(func(tx pgx.Tx) error { return s.svc.Reactivate(context.Background(), tx, s.org, s.bob, "scim:idp-1") })
	}
	_, err := s.pool.Exec(context.Background(),
		"UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE org_id = $1 AND user_id = $2", s.other, s.bob)
	require.NoError(t, err)
	const otherDisabled = "SELECT count(*) FROM membership WHERE org_id = $1 AND disabled_at IS NOT NULL"
	require.Equal(t, 1, s.count(otherDisabled, s.other))
	require.NoError(t, s.deprovision(s.bob, ReasonSCIM, "scim:idp-1"))
	require.Nil(t, enabledAt(s.org, s.bob), "disabled, never enabled again")

	require.NoError(t, reactivate())
	at := enabledAt(s.org, s.bob)
	require.NotNil(t, at)
	assert.WithinDuration(t, time.Now(), *at, time.Minute)
	assert.Nil(t, enabledAt(s.org, s.alice))
	assert.Nil(t, enabledAt(s.other, s.bob))
	assert.Equal(t, 1, s.count(otherDisabled, s.other))

	require.NoError(t, reactivate(), "enabled: nothing to do")
	assert.Equal(t, at, enabledAt(s.org, s.bob))
}
