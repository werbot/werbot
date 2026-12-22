package gcpconsole

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/console"
)

// The addresses Google documents for a workforce pool provider: data only.
const (
	sp  = "https://iam.googleapis.com/locations/global/workforcePools/pool/providers/werbot"
	acs = "https://auth.cloud.google/signin-callback/locations/global/workforcePools/pool/providers/werbot"
)

func TestGCPConsoleRegistered(t *testing.T) {
	ty, ok := connector.Lookup("gcp_console")
	require.True(t, ok)
	assert.Equal(t, connector.CategoryClouds, ty.Category)
	assert.Equal(t, "L1", ty.Level)
	assert.Equal(t, []string{"gcp_console.connect"}, ty.Actions)
	assert.Empty(t, ty.Kinds, "no gateway session")
	assert.Empty(t, ty.Credentials)
	_, ok, err := ty.EndpointOf([]byte(`{}`))
	require.NoError(t, err)
	assert.False(t, ok, "nothing to dial")
}

func TestGCPConsoleDefaults(t *testing.T) {
	c := &gcpconsolev1.Config{SpEntityId: sp, AcsUrl: acs}
	require.NoError(t, Validate(c))
	assert.Equal(t, sp, c.GetSpEntityId())
	assert.Equal(t, acs, c.GetAcsUrl())
	assert.Equal(t, console.NameIDPersistent, c.GetNameIdFormat())
	assert.Equal(t, map[string]string{"email": "email", "groups": "groups"}, c.GetAttributes())

	c = &gcpconsolev1.Config{SpEntityId: sp, AcsUrl: acs, NameIdFormat: console.NameIDEmail, Attributes: map[string]string{"mail": "email"}}
	require.NoError(t, Validate(c))
	assert.Equal(t, console.NameIDEmail, c.GetNameIdFormat(), "a given value stays")
	assert.Equal(t, map[string]string{"mail": "email"}, c.GetAttributes())

	require.EqualError(t, Validate(&gcpconsolev1.Config{SpEntityId: sp}), "acs_url must be an https URL")
	require.ErrorContains(t, Validate(&gcpconsolev1.Config{AcsUrl: acs}), "sp_entity_id")
	assert.Error(t, Validate(wrapperspb.String("x")))
}
