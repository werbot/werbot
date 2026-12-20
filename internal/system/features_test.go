package system_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/system"
)

func getFeatures(ctx context.Context, s *system.Service) (*werbotv1.GetFeaturesResponse, error) {
	res, err := s.GetFeatures(ctx, connect.NewRequest(&werbotv1.GetFeaturesRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func TestGetFeatures(t *testing.T) {
	e := newLicEnv(t)
	admin := e.as(e.f.OwnerID) // the instance admin: the license details too

	community, err := getFeatures(admin, system.New(system.Config{}))
	require.NoError(t, err)
	assert.Equal(t, "community", community.GetEdition())
	assert.Equal(t, "none", community.GetStatus())
	assert.Empty(t, community.GetFeatures())
	assert.Nil(t, community.GetExpiresAt())
	assert.Nil(t, community.GetLimits())
	assert.False(t, community.GetLlmConfigured())

	llmOrgs := map[uuid.UUID]bool{e.f.OrgID: true}
	ee := system.New(system.Config{Enterprise: true, Licenses: e.lic,
		LLMConfigured: func(_ context.Context, org uuid.UUID) (bool, error) { return llmOrgs[org], nil }})
	unlicensed, err := getFeatures(admin, ee)
	require.NoError(t, err)
	assert.Equal(t, "enterprise", unlicensed.GetEdition())
	assert.Equal(t, "none", unlicensed.GetStatus())
	assert.Empty(t, unlicensed.GetFeatures())
	assert.Nil(t, unlicensed.GetLimits())
	assert.Nil(t, unlicensed.GetUsage().GetComputedAt(), "not counted yet")

	_, err = e.set(e.as(e.f.OwnerID), e.token(t, nil))
	require.NoError(t, err)
	require.NoError(t, e.lic.Load(context.Background()))
	_, err = e.sys.Exec(context.Background(), "UPDATE installation SET active_users = 3, active_agents = 1, usage_at = now()")
	require.NoError(t, err)
	got, err := getFeatures(admin, ee)
	require.NoError(t, err)
	assert.Equal(t, "enterprise", got.GetEdition())
	assert.Equal(t, "valid", got.GetStatus())
	assert.Equal(t, []string{"saml"}, got.GetFeatures())
	assert.True(t, e.now.AddDate(1, 0, 0).Equal(got.GetExpiresAt().AsTime()))
	assert.Equal(t, int32(5), got.GetLimits().GetActiveUsers())
	assert.Equal(t, int32(2), got.GetLimits().GetActiveAgents())
	assert.Equal(t, int32(3), got.GetUsage().GetActiveUsers())
	assert.Equal(t, int32(1), got.GetUsage().GetActiveAgents())
	assert.NotNil(t, got.GetUsage().GetComputedAt())
	assert.True(t, got.GetLlmConfigured())

	_, err = getFeatures(context.Background(), ee)
	assertCode(t, err, connect.CodeUnauthenticated, "")
	agent := e.f.Principal(e.f.MemberID)
	run := uuid.New()
	agent.AgentID, agent.RunID = &run, &run
	_, err = getFeatures(principal.With(context.Background(), agent), ee)
	assertCode(t, err, connect.CodePermissionDenied, "")
}
