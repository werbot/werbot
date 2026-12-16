package modules

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

// TestNotifyChannelsModeration: Host.NotifyChannels queues a notification
// in the module's tx for the channels whose feature is enforced; the
// channel gets it as sent, never with an approval.
func TestNotifyChannelsModeration(t *testing.T) {
	e := startChannels(t, chatops)
	var h sdk.Host = e.host.mods[0]
	n := sdk.Notification{OrgID: e.f.OrgID, Kind: sdk.NotifyModeration, Recipients: []uuid.UUID{e.f.AdminID},
		Title: "Session waits for a moderator", Text: "alice on pg", URL: "https://werbot.test/ee/moderation/1",
		Approval: &sdk.Approval{ID: e.a.ID, OrgID: e.f.OrgID}}
	notify := func(n sdk.Notification) error {
		return pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error { return h.NotifyChannels(t.Context(), tx, n) })
	}
	jobs := func() int {
		var c int
		require.NoError(t, e.pool.QueryRow(t.Context(), `SELECT count(*) FROM river_job WHERE kind = 'notify.channel'`).Scan(&c))
		return c
	}

	require.NoError(t, notify(n))
	got := e.received(t)
	assert.Nil(t, got.Approval, "a module notification carries no approval")
	got.Approval, n.Approval = nil, nil
	assert.Equal(t, n, got)
	require.Equal(t, 1, jobs())

	rollback := errors.New("rollback")
	err := pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		require.NoError(t, h.NotifyChannels(t.Context(), tx, n))
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	e.grant.Store(&grants{sdk.FeatureOnCall: {Enforce: true}})
	require.NoError(t, notify(n))
	assert.Equal(t, 1, jobs(), "nothing from a rolled back tx, nothing for a channel without its feature")
}
