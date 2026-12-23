package kubeproxy_test

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// Commands of several sessions that flood until the gateway has nothing left stop there,
// and every other command runs to its end on what each may hold: both directions whole,
// and the exit code.
func TestHeldFullGatewayServesOthers(t *testing.T) {
	const sessions, each, fit, size = 3, 8, 10, 8 << 20
	const limit = fit * (kubeproxy.MaxHeld - kubeproxy.FreeHeld)
	used := kubeproxy.SetHeld(t, limit)
	kubeproxy.SetEndGrace(t, 50*time.Millisecond)
	f := newTide()
	var floods []*execEnv
	for range sessions {
		e := newExecEnvOf(t, (*execEnv).overHTTP, flooded(f))
		e.kids.forget = true
		e.unread(t, rawSPDY, each)
		floods = append(floods, e)
	}
	f.flow(t, sessions*each)
	still(t, f.sent.Load)
	full := used()
	require.Greater(t, full, int64(limit-128<<10-1024), "positive control: the gateway is full")

	good := newExecEnv(t, (*execEnv).overTLS, func(_ context.Context, c *kubetest.Command) error {
		if _, err := io.Copy(c.Stdout, c.Stdin); err != nil {
			return err
		}
		return &kubeproxy.ExitError{Code: 3}
	})
	good.kids.forget = true
	want := pattern(size)
	for protocol := range protocols {
		if protocol == "WebSocket v4" { // cannot end its input
			continue
		}
		var out bytes.Buffer
		require.EqualError(t, good.at.stream(t, protocol, execPath, command("cat"), remotecommand.StreamOptions{Stdin: bytes.NewReader(want), Stdout: &out}), "command terminated with exit code 3", protocol)
		require.True(t, bytes.Equal(want, out.Bytes()), "every byte came back over %s", protocol)
	}
	require.LessOrEqual(t, used(), int64(limit))
	require.GreaterOrEqual(t, used(), full-128<<10, "it is full still")

	for _, e := range floods {
		require.Empty(t, e.sink.kept(), "none was ended")
		e.end(reason("terminated"))
		for range each {
			e.half().requireEnded(t, 10*time.Second)
		}
	}
	requireGivenBack(t, used)
}
