package gateway

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/metrics"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// Without a gate the list is nil and costs no allocation; gates come back in
// the order added.
func TestRuntimeGatesNoAlloc(t *testing.T) {
	var none *Runtime
	rt := NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	for _, r := range []*Runtime{none, rt} {
		assert.Nil(t, r.gates())
		assert.Zero(t, testing.AllocsPerRun(100, func() { _ = r.gates() }))
	}
	none.AddGate(Gate{Feature: "x"}) // a nil Runtime ignores it

	rt.AddGate(Gate{Feature: "a"})
	first := rt.gates()
	rt.AddGate(Gate{Feature: "b"})
	require.Len(t, rt.gates(), 2)
	assert.Equal(t, []string{"a", "b"}, []string{rt.gates()[0].Feature, rt.gates()[1].Feature})
	assert.Len(t, first, 1, "a snapshot: a later AddGate does not change it")
}

// The kinds of the sdk are the connector kinds.
func TestGateKindsMatchConnector(t *testing.T) {
	assert.Equal(t, []string{string(connector.KindTerminal), string(connector.KindExec), string(connector.KindStream),
		string(connector.KindDatagram)}, []string{sdkgw.KindTerminal, sdkgw.KindExec, sdkgw.KindStream, sdkgw.KindDatagram})
}

// A module sees the session kind and the category and kinds of the resource
// type; a gate's copy of the session has no secret.
func TestSDKSessionKindAndCategory(t *testing.T) {
	p := newPipeline(&fakeControl{connected: true}, Config{MaxDuration: time.Hour}, slog.New(slog.DiscardHandler))
	t.Cleanup(p.stopNow)
	s := &Session{ID: uuid.New(), Kind: KindStream, User: User{ID: uuid.New(), Login: "alice"},
		Resource: Resource{ID: uuid.New(), Name: "pg", Type: "postgres", Config: []byte(`{}`)},
		Secret:   Secret{Kind: "password", Value: []byte("pw-marker-gate")}}

	got := p.sdkSession(s)
	assert.Equal(t, sdkgw.KindStream, got.Kind)
	assert.Equal(t, "databases", got.Resource.Category)
	assert.Equal(t, []string{sdkgw.KindStream}, got.Resource.Kinds)
	assert.Equal(t, "pw-marker-gate", string(got.Secret.Value), "positive control: an issuer gets the secret")

	g := p.gateSession(s)
	assert.Equal(t, sdkgw.Secret{}, g.Secret, "a gate never gets the secret")
	got.Secret = sdkgw.Secret{}
	assert.Equal(t, got, g, "otherwise the same session")

	ssh := p.sdkResource(Resource{ID: uuid.New(), Type: "ssh"})
	assert.Equal(t, "servers", ssh.Category)
	assert.Equal(t, []string{sdkgw.KindTerminal, sdkgw.KindExec, sdkgw.KindStream}, ssh.Kinds)
}
