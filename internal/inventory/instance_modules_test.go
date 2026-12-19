package inventory_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestInstanceModules: the modules of an instance of the organization; an
// instance of another organization and an unknown one are NotFound; no
// organization is refused before any read.
func TestInstanceModules(t *testing.T) {
	e := gwSetup(t)
	ctx := context.Background()
	inst := dbtest.Instance(t, e.pool, e.org, e.newPool(t, "edge").ID)
	_, err := e.sys.Exec(ctx, "UPDATE gateway_instance SET modules = '{dyncreds}' WHERE id = $1", inst)
	require.NoError(t, err)

	mods, err := e.gw.InstanceModules(ctx, e.org, inst)
	require.NoError(t, err, "positive control")
	assert.Equal(t, []string{"dyncreds"}, mods)

	_, other := e.otherOrg(t)
	_, err = e.gw.InstanceModules(ctx, other, inst)
	require.ErrorIs(t, err, apperr.ErrNotFound, "an instance of another organization")
	_, err = e.gw.InstanceModules(ctx, e.org, uuid.New())
	require.ErrorIs(t, err, apperr.ErrNotFound)
	_, err = e.gw.InstanceModules(ctx, uuid.Nil, inst)
	require.ErrorIs(t, err, dbx.ErrNoOrg, "read in the organization, never installation-wide")
}
