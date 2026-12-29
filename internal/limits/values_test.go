package limits

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// TestValues: every limit that has a value is answered, with the value Value
// gives, for the organization asked about.
func TestValues(t *testing.T) {
	e := newEnv(t)
	all := []sdk.Limit{sdk.LimitActiveHumans, sdk.LimitActiveAgents, sdk.LimitGatewayPools, sdk.LimitAuditRetentionDays,
		sdk.LimitRecordingRetentionDays, sdk.LimitRelayConnections, sdk.LimitOwnStorage, sdk.LimitAPIRate, sdk.LimitStatementTimeoutMS,
		sdk.LimitChildOrganizations}
	plan := map[sdk.Limit]int64{}
	for i, l := range all {
		plan[l] = int64(10 + i)
	}
	plan[sdk.LimitRecordingRetentionDays] = 0 // below 1 day: ignored
	plan[sdk.LimitActiveAgents] = -1          // counts as 0
	e.src.set(e.a.ID, sdk.Plan{Limits: plan})
	two, many := int64(2), int64(99)
	e.own(t, e.a.ID, sdk.LimitGatewayPools, &two)
	e.own(t, e.a.ID, sdk.LimitActiveHumans, &many) // above the plan: the plan holds
	e.own(t, e.b.ID, sdk.LimitAPIRate, &two)       // B has no plan limit

	values := func(org Org, tn uuid.UUID) (out map[sdk.Limit]int64) {
		require.NoError(t, e.inOrg(t, tn, func(tx pgx.Tx) (err error) {
			out, err = org.Values(t.Context(), tx)
			return err
		}))
		return out
	}
	a := e.svc.For(t.Context(), e.a.ID)
	want := map[sdk.Limit]int64{}
	for i, l := range all {
		want[l] = int64(10 + i)
	}
	want[sdk.LimitGatewayPools], want[sdk.LimitActiveAgents] = 2, 0
	delete(want, sdk.LimitRecordingRetentionDays)
	assert.Equal(t, want, values(a, e.a.ID))
	require.NoError(t, e.inOrg(t, e.a.ID, func(tx pgx.Tx) error {
		for _, l := range all {
			v, limited, err := a.Value(t.Context(), tx, l)
			require.NoError(t, err)
			w, ok := want[l]
			assert.Equal(t, ok, limited, l)
			assert.Equal(t, w, v, l)
		}
		return nil
	}))
	// werbot_system sees the rows of B: the query alone keeps them out of A's.
	require.NoError(t, dbx.System(t.Context(), e.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		got, err := a.Values(t.Context(), tx)
		assert.Equal(t, want, got, "as werbot_system")
		return err
	}))
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, e.inOrg(t, e.a.ID, func(tx pgx.Tx) error {
		got, err := e.svc.For(gone, e.a.ID).Values(t.Context(), tx)
		assert.ErrorIs(t, err, context.Canceled, "a caller that gave up reads no limit")
		assert.Empty(t, got)
		return nil
	}))
	assert.Equal(t, map[sdk.Limit]int64{sdk.LimitAPIRate: 2}, values(e.svc.For(t.Context(), e.b.ID), e.b.ID))
	assert.Empty(t, values(Org{}, e.a.ID), "an unknown plan applies no limit, whatever org_limit says")
}
