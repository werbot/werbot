package gateway

import (
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// deploy/install.sh takes "tunnel: connected" as the proof of a live tunnel:
// one line per stream that delivered a usable snapshot, none for a refused one.
func TestTunnelLogsConnected(t *testing.T) {
	const line = `level=INFO msg="tunnel: connected"`
	e := newTunnelEnv(t, func(n int) attempt {
		switch n {
		case 0:
			return attempt{reject: connect.NewError(connect.CodeInternal, errors.New("no"))}
		case 1:
			return attempt{snap: testSnap("v1"), closeWith: connect.NewError(connect.CodeInternal, errors.New("boom"))}
		}
		return attempt{snap: testSnap("v1")}
	}, time.Hour)
	lines := func() int { return strings.Count(e.log.String(), line+"\n") }
	e.run(t, nil)
	require.Eventually(t, func() bool { return e.f.attempts() >= 2 }, 2*time.Second, time.Millisecond)
	refused, _, _ := strings.Cut(e.log.String(), "tunnel: stream failed")
	require.NotContains(t, refused, line)
	require.Eventually(t, func() bool { return e.f.attempts() == 3 && e.c.Connected() }, 2*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return lines() == 2 }, 2*time.Second, time.Millisecond)

	// Readiness that comes and goes within one stream is no new connection.
	e.f.push <- snapMsg(&gatewayv1.Snapshot{Version: "v2", CedarPolicies: "garbage ((("})
	require.Eventually(t, func() bool { return !e.c.Connected() }, 2*time.Second, time.Millisecond)
	e.f.push <- snapMsg(testSnap("v3"))
	require.Eventually(t, e.c.Connected, 2*time.Second, time.Millisecond)
	require.Equal(t, "v3", e.c.Policy().Version())
	require.Never(t, func() bool { return lines() != 2 }, 50*time.Millisecond, 10*time.Millisecond)
}
