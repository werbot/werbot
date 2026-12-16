package redisconnector

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// TestReplicationRefusedGated: in a gated session (RestrictAll) SYNC and
// PSYNC keep the refusal of every session; neither reaches the database and
// the session goes on.
func TestReplicationRefusedGated(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{restrict: gateway.RestrictAll})
	c := g.client(t)
	require.Equal(t, "+PONG\r\n", c.do(t, "PING"), "positive control: the gated session runs")
	for _, args := range [][]string{{"SYNC"}, {"PSYNC", "?", "-1"}, {"psync", "replid", "1"}} {
		require.Equal(t, "-ERR werbot: "+strings.ToUpper(args[0])+" is not supported\r\n", c.do(t, args...), args)
	}
	require.Equal(t, "+PONG\r\n", c.do(t, "PING"), "the session goes on")
	require.NoError(t, c.close(t, g))
	require.Equal(t, []string{"AUTH app " + appPass, "PING", "PING"}, f.texts())
}
