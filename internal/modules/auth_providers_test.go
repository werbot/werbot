package modules

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/sdk"
)

// listingConnector is a stubConnector that lists its providers in a transaction.
type listingConnector struct{ stubConnector }

func (c *listingConnector) ListProviders(context.Context, pgx.Tx, uuid.UUID) ([]sdk.IdPInfo, error) {
	c.calls++
	return []sdk.IdPInfo{{ID: uuid.New(), Name: "corp"}}, nil
}

// TestListProvidersByOrgPlan: a provider counts only where the license and the plan have
// its feature; about a connector without ListProviders the host says that it cannot tell,
// and only where the feature is granted.
func TestListProvidersByOrgPlan(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	list := func(inner sdk.AuthConnector, g grants, org uuid.UUID) ([]sdk.IdPInfo, error) {
		plans, _ := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML), b: planOf(sdk.FeatureLDAP)})
		conns := identity.NewConnectors()
		var h sdk.Host
		newTestHost(t, Config{Connectors: conns, Plans: plans}, g, connectorModule(inner, &h, sdk.FeatureSAML))
		c, ok := conns.Get("saml")
		require.True(t, ok)
		return c.(sdk.ProviderLister).ListProviders(t.Context(), nil, org)
	}
	licensed := grants{sdk.FeatureSAML: full}
	inner := &listingConnector{stubConnector{kind: "saml", feature: sdk.FeatureSAML}}
	got, err := list(inner, licensed, a)
	require.NoError(t, err)
	assert.Len(t, got, 1, "positive control: A")
	for name, tc := range map[string]struct {
		g   grants
		org uuid.UUID
	}{"plan of B": {licensed, b}, "no license": {grants{}, a}} {
		got, err := list(inner, tc.g, tc.org)
		require.NoError(t, err, name)
		assert.Empty(t, got, name)
	}
	assert.Equal(t, 2, inner.calls, "A and B; not asked without the license")

	bare := &stubConnector{kind: "saml", feature: sdk.FeatureSAML}
	_, err = list(bare, licensed, a)
	require.ErrorIs(t, err, sdk.ErrNotSupported)
	_, err = list(bare, licensed, b)
	require.NoError(t, err)
}
