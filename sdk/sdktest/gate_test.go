package sdktest_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/gateway"
	"github.com/werbot/werbot/sdk/sdktest"
)

var _ gateway.GateControl = (*sdktest.GateControl)(nil)

func TestSDKTestGateControl(t *testing.T) {
	c := sdktest.NewGateControl()
	assert.False(t, c.CanWait(), "not waitable by default")
	assert.Empty(t, c.Last())
	c.Waitable = true
	assert.True(t, c.CanWait())

	c.Wait("w")
	c.Start()
	c.Pause("lunch")
	c.Resume()
	c.Terminate("bye")
	assert.Equal(t, []string{"wait:w", "start", "pause:lunch", "resume", "terminate:bye"}, c.Calls)
	assert.Equal(t, "terminate:bye", c.Last())

	e := gateway.GateEvent{Type: gateway.GateJoined, UserID: uuid.New(), Login: "mod"}
	c.Send(e)
	require.Equal(t, e, <-c.Events())
	c.Close()
	_, open := <-c.Events()
	assert.False(t, open, "Close closes Events")
}

// gate is a SessionGate that applies to every session and starts it.
type gate struct{}

func (gate) Feature() sdk.Feature         { return sdk.FeatureModeratedSessions }
func (gate) Applies(gateway.Session) bool { return true }
func (gate) Admit(_ context.Context, _ gateway.Session, ctl gateway.GateControl) error {
	ctl.Start()
	return nil
}

func TestSDKTestGatewayHostGates(t *testing.T) {
	h := sdktest.NewGatewayHost(t)
	h.AddSessionGate(gate{})
	require.Equal(t, []sdk.SessionGate{gate{}}, h.Gates)

	c := sdktest.NewGateControl()
	require.NoError(t, h.Gates[0].Admit(t.Context(), gateway.Session{}, c))
	assert.Equal(t, []string{"start"}, c.Calls)
}

// Resource hands out a copy of the kinds a gate classifies by.
func TestSDKTestResourceKinds(t *testing.T) {
	h := sdktest.NewGatewayHost(t)
	id := uuid.New()
	h.Resources[id] = gateway.Resource{ID: id, Type: "postgres", Category: "databases", Kinds: []string{gateway.KindStream}}
	r, _ := h.Resource(id)
	assert.Equal(t, "databases", r.Category)
	r.Kinds[0] = gateway.KindTerminal
	again, _ := h.Resource(id)
	assert.Equal(t, []string{gateway.KindStream}, again.Kinds, "a copy")
}
