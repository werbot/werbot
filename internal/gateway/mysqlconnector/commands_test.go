package mysqlconnector

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
)

// commandsSent are the commands the database's handler saw other than texts.
func commandsSent(g *gw) []string {
	var out []string
	for _, q := range g.db.Queries() {
		if strings.HasPrefix(q, "COMMAND ") {
			out = append(out, q)
		}
	}
	return out
}

func TestDeniedCommands(t *testing.T) {
	g := serveGW(t, gwOpts{})
	for _, c := range []struct {
		cmd  byte
		name string
	}{{0x12, "COM_BINLOG_DUMP"}, {0x1e, "COM_BINLOG_DUMP_GTID"}, {0x15, "COM_REGISTER_SLAVE"}, {0x40, "0x40"}, {0x00, "COM_SLEEP"}} {
		require.Equal(t, deniedErr("werbot: command "+c.name+" is not allowed"), errOf(t, g.cmd(t, c.cmd, 1, 2)), c.name)
	}
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err, "the session goes on")
	require.Equal(t, deniedErr("werbot: command COM_CHANGE_USER is not allowed"), errOf(t, g.cmd(t, mysql.COM_CHANGE_USER, 'x', 0)))
	require.ErrorIs(t, g.ended(t), gateway.ErrDenied, "COM_CHANGE_USER ends the session")
	require.Empty(t, commandsSent(g))
	e := g.rec.all()
	require.Equal(t, "deny", entryOf(t, e, "command", "COM_BINLOG_DUMP").Decision)
	require.Equal(t, "1227 (42000): werbot: command 0x40 is not allowed", entryOf(t, e, "command", "0x40").Error)
	require.Equal(t, "deny", entryOf(t, e, "command", "COM_CHANGE_USER").Decision)

	// an agent never resets its read-only session
	agent := serveGW(t, gwOpts{cfg: func(c *mysqlv1.Config) { c.AgentUsername = "app" },
		hooks: gateway.SessionHooks{PDP: &testPDP{}, Limits: &gateway.AgentLimits{MaxRows: 10, MaxQueries: 10, StatementTimeout: time.Second}}})
	require.Equal(t, deniedErr("werbot: command COM_RESET_CONNECTION is not allowed"), errOf(t, agent.cmd(t, mysql.COM_RESET_CONNECTION)))
	require.Empty(t, commandsSent(agent))
	require.True(t, sent(agent.db, "SET SESSION TRANSACTION READ ONLY"))
}

func TestLegacyCommandsDenied(t *testing.T) {
	g := serveGW(t, gwOpts{})
	for cmd, name := range map[byte]string{0x05: "COM_CREATE_DB", 0x06: "COM_DROP_DB", 0x07: "COM_REFRESH", 0x08: "COM_SHUTDOWN",
		0x0a: "COM_PROCESS_INFO", 0x0d: "COM_DEBUG", 0x13: "COM_TABLE_DUMP", 0xfa: "COM_STMT_BULK_EXECUTE"} {
		require.Equal(t, deniedErr("werbot: command "+name+" is not allowed"), errOf(t, g.cmd(t, cmd, 'x')), fmt.Sprintf("0x%02x", cmd))
	}
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err, "the session goes on")
	require.Empty(t, commandsSent(g))
}

// denyKill denies texts that kill.
func denyKill(r gateway.AccessRequest) gateway.Decision {
	if strings.HasPrefix(r.Command, "KILL") || strings.HasPrefix(r.Command, "SHOW COLUMNS FROM `secret`") {
		return gateway.Decision{Message: "no"}
	}
	return gateway.Decision{Allow: true}
}

func TestFieldListAndKillChecked(t *testing.T) {
	pdp := &testPDP{}
	g := serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}})
	fields, err := g.cli.FieldList("t", "")
	require.NoError(t, err)
	require.Len(t, fields, 1)
	require.Equal(t, "SHOW COLUMNS FROM `t`", pdp.last(t).Command)
	require.Equal(t, mysql.OK_HEADER, g.cmd(t, append([]byte{mysql.COM_PROCESS_KILL}, le32(5)...)...)[0])
	require.Equal(t, "KILL CONNECTION 5", pdp.last(t).Command)
	require.True(t, sent(g.db, "KILL CONNECTION 5"), "the database gets the kill as a text")
	e := g.entries(t)
	require.Equal(t, "allow", entryOf(t, e, "command", "SHOW COLUMNS FROM `t`").Decision)
	require.Equal(t, "allow", entryOf(t, e, "query", "KILL CONNECTION 5").Decision)

	pdp = &testPDP{rule: denyKill}
	g = serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}})
	_, err = g.cli.FieldList("secret", "")
	require.Equal(t, deniedErr("werbot: query denied: no"), unwrapMy(t, err))
	require.Equal(t, deniedErr("werbot: query denied: no"), errOf(t, g.cmd(t, append([]byte{mysql.COM_PROCESS_KILL}, le32(5)...)...)))
	require.False(t, sent(g.db, "KILL CONNECTION 5"))
}

func TestFieldListNameEscaped(t *testing.T) {
	pdp := &testPDP{}
	g := serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}})
	_, err := g.cli.FieldList("t`x", "")
	require.NoError(t, err)
	require.Equal(t, "SHOW COLUMNS FROM `t``x`", pdp.last(t).Command)
}

func TestPassThroughCommands(t *testing.T) {
	g := serveGW(t, gwOpts{})
	require.NoError(t, g.cli.Ping())
	require.Equal(t, mysql.OK_HEADER, g.cmd(t, mysql.COM_STATISTICS)[0])
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.Len(t, g.entries(t), 1, "ping and statistics are not querylog lines")
}
