package gateway_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/sdk/gateway"
)

// The gate event types and session kinds are frozen v1 values: modules
// compare them with what the core sends.
func TestGateConstants(t *testing.T) {
	assert.Equal(t, []string{"joined", "left", "pause", "resume", "terminate"},
		[]string{gateway.GateJoined, gateway.GateLeft, gateway.GatePause, gateway.GateResume, gateway.GateTerminate})
	assert.Equal(t, []string{"terminal", "exec", "stream", "datagram", "http"},
		[]string{gateway.KindTerminal, gateway.KindExec, gateway.KindStream, gateway.KindDatagram, gateway.KindHTTP})
}
