package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestItemsUnderRLS: the rights of each of two organizations list its own
// member's agent, binding, grant and team with their names, and no id of
// the other organization.
func TestItemsUnderRLS(t *testing.T) {
	svc, pool, _, _, _ := newTestService(t)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	for _, c := range []struct{ own, other dbtest.Tenant }{{a, b}, {b, a}} {
		items, err := svc.Items(t.Context(), c.own.ID, sdk.AccessScope{})
		require.NoError(t, err)
		var ids []uuid.UUID
		for _, it := range items {
			assert.NotEmpty(t, it.SubjectName, "%s %s", it.Kind, it.TargetID)
			assert.NotEmpty(t, it.TargetName, "%s %s", it.Kind, it.TargetID)
			ids = append(append(ids, it.SubjectID, it.TargetID), it.ResourceIDs...)
		}
		assert.Subset(t, ids, []uuid.UUID{c.own.Member, c.own.Agent, c.own.Binding, c.own.Grant, c.own.Team, c.own.Resource},
			"positive control: %s sees its own rights", c.own.Name)
		for _, id := range c.other.IDs() {
			assert.NotContains(t, ids, id, "%s lists an id of %s", c.own.Name, c.other.Name)
		}
	}
}
