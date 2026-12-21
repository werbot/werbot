package inventory_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	_ "github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/inventory"
)

// TestAgentSlotRefusedForSite: agents reach a site with its primary
// credential, so it has no agent_readonly slot although it has a query action.
func TestAgentSlotRefusedForSite(t *testing.T) {
	e := setup(t)
	creds := newFakeCreds()
	h := inventory.NewHandler(e.svc, creds, nil, nil, nil)
	res, err := h.CreateResource(e.ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{Name: "app", Type: "site",
		ConfigJson: `{"upstream":"https://app.example.test"}`}))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	set := func(slot string) error {
		_, err := h.SetCredential(e.ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{ResourceId: id, Slot: slot, Kind: "api_key", Value: []byte("x")}))
		return err
	}
	require.NoError(t, set("primary"))
	stored := map[credKey]connector.CredentialKind{{uuid.MustParse(id), "primary"}: connector.CredentialAPIKey}
	assert.Equal(t, stored, creds.m)

	_, clearErr := h.ClearCredential(e.ctx, connect.NewRequest(&werbotv1.ClearCredentialRequest{ResourceId: id, Slot: "agent_readonly"}))
	for name, err := range map[string]error{"set": set("agent_readonly"), "clear": clearErr} {
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
		assert.ErrorContains(t, err, "resource type has no agent credential slot", name)
	}
	assert.Equal(t, stored, creds.m, "a refused request changes nothing")
}
