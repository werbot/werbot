package mysqlconnector

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// TestReplicationRefusedGated: in a gated session (RestrictAll) the binlog
// and replica commands keep the refusal of every session; none reaches the
// database and the session goes on.
func TestReplicationRefusedGated(t *testing.T) {
	g := serveGW(t, gwOpts{restrict: gateway.RestrictAll})
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err, "positive control: the gated session runs")
	cmds := map[byte]string{0x12: "COM_BINLOG_DUMP", 0x1e: "COM_BINLOG_DUMP_GTID", 0x15: "COM_REGISTER_SLAVE"}
	for cmd, name := range cmds {
		require.Equal(t, deniedErr("werbot: command "+name+" is not allowed"), errOf(t, g.cmd(t, cmd, 1, 2)), name)
	}
	_, err = g.cli.Execute("SELECT 1")
	require.NoError(t, err, "the session goes on")
	require.NoError(t, g.cli.Close())
	require.NoError(t, g.ended(t))
	require.Empty(t, commandsSent(g))
	for _, name := range cmds {
		require.Equal(t, "deny", entryOf(t, g.rec.Entries(), "command", name).Decision, name)
	}
}
