package sdktest_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/gateway"
	"github.com/werbot/werbot/sdk/sdktest"
)

// filter is an OutputFilter that no rule applies to.
type filter struct{}

func (filter) Feature() sdk.Feature { return sdk.FeaturePIIMasking }
func (filter) Session(context.Context, gateway.Session) (sdk.SessionFilter, error) {
	return nil, nil
}

func TestSDKTestGatewayHostFilters(t *testing.T) {
	h := sdktest.NewGatewayHost(t)
	assert.Empty(t, h.Filters)
	h.AddOutputFilter(filter{})
	require.Equal(t, []sdk.OutputFilter{filter{}}, h.Filters)

	sf, err := h.Filters[0].Session(t.Context(), gateway.Session{})
	require.NoError(t, err)
	assert.Nil(t, sf, "no rule applies")
}
