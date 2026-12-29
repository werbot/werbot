package sdk_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/sdk"
)

// The values are keys in the database, the API and plan sources: they never change.
func TestLimitValues(t *testing.T) {
	got := []sdk.Limit{
		sdk.LimitActiveHumans, sdk.LimitActiveAgents, sdk.LimitGatewayPools,
		sdk.LimitAuditRetentionDays, sdk.LimitRecordingRetentionDays, sdk.LimitRelayConnections,
		sdk.LimitOwnStorage, sdk.LimitAPIRate, sdk.LimitStatementTimeoutMS,
		sdk.LimitChildOrganizations,
	}
	assert.Equal(t, []sdk.Limit{
		"active_humans", "active_agents", "gateway_pools",
		"audit_retention_days", "recording_retention_days", "relay_connections",
		"own_storage", "api_rate", "statement_timeout_ms",
		"child_organizations",
	}, got)
	seen := map[sdk.Limit]bool{}
	for _, l := range got {
		assert.Regexp(t, `^[a-z][a-z0-9_]{0,63}$`, string(l))
		assert.False(t, seen[l], "duplicate %s", l)
		seen[l] = true
	}
}

func TestPlanStateValues(t *testing.T) {
	assert.Equal(t, []sdk.PlanState{"active", "past_due", "frozen", "free"},
		[]sdk.PlanState{sdk.PlanActive, sdk.PlanPastDue, sdk.PlanFrozen, sdk.PlanFree})
}

func TestErrLimitReached(t *testing.T) {
	assert.EqualError(t, sdk.ErrLimitReached, "plan limit reached")
	assert.True(t, errors.Is(fmt.Errorf("%w: x", sdk.ErrLimitReached), sdk.ErrLimitReached))
}
