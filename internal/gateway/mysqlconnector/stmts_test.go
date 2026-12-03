package mysqlconnector

import (
	"encoding/binary"
	"strconv"
	"strings"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

const prepared = "SELECT * FROM t WHERE id = ?"

func TestPreparedStatement(t *testing.T) {
	pdp := &connectortest.PDP{}
	g := serveGW(t, gwOpts{db: mysqltest.Options{Rows: 1, RowWidth: 2}, hooks: gateway.SessionHooks{PDP: pdp}})
	st, err := g.cli.Prepare(prepared)
	require.NoError(t, err)
	require.Equal(t, prepared, pdp.Last(t).Command)
	require.NoError(t, g.cli.UseDB("app2"))
	for i := 1; i <= 3; i++ {
		r, err := st.Execute(i)
		require.NoError(t, err)
		require.Equal(t, 1, r.RowNumber())
	}
	require.NoError(t, st.Close())
	e := g.entries(t)
	parse := entryOf(t, e, "parse", prepared)
	require.Equal(t, "allow", parse.Decision)
	require.NotEmpty(t, parse.Statement)
	var params [][]string
	for _, x := range e {
		if x.Kind == "execute" {
			require.Equal(t, parse.Statement, x.Statement)
			require.Equal(t, "app", x.DB, "an execute runs in the database of its prepare")
			params = append(params, x.Params)
		}
	}
	require.Equal(t, [][]string{{"1"}, {"2"}, {"3"}}, params)

	g = serveGW(t, gwOpts{cfg: func(c *mysqlv1.Config) { c.RecordParams = new(false) }})
	st, err = g.cli.Prepare(prepared)
	require.NoError(t, err)
	_, err = st.Execute(7)
	require.NoError(t, err)
	e = g.entries(t)
	require.Nil(t, entryOf(t, e, "execute", prepared).Params, "record_params false keeps no parameters")
}

// executeCmd is a COM_STMT_EXECUTE of id without parameters.
func executeCmd(id uint32) []byte {
	return append(append([]byte{mysql.COM_STMT_EXECUTE}, le32(id)...), 0, 1, 0, 0, 0)
}

func executed(db *mysqltest.DB) bool {
	for _, q := range db.Queries() {
		if strings.HasPrefix(q, "EXECUTE ") {
			return true
		}
	}
	return false
}

func TestUnknownStatementDenied(t *testing.T) {
	g := serveGW(t, gwOpts{})
	require.Equal(t, deniedErr("werbot: unknown statement 99"), errOf(t, g.cmd(t, executeCmd(99)...)))
	require.Equal(t, deniedErr("werbot: unknown statement 99"), errOf(t, g.cmd(t, append([]byte{mysql.COM_STMT_RESET}, le32(99)...)...)))
	require.Equal(t, deniedErr("werbot: unknown statement 99"), errOf(t, g.cmd(t, append(append([]byte{0x1c}, le32(99)...), le32(1)...)...)))
	require.False(t, executed(g.db))
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err, "the session goes on")
	require.Equal(t, "deny", entryOf(t, g.entries(t), "execute", "").Decision)
}

// prepareRaw prepares text with a raw COM_STMT_PREPARE (no parameters, no
// columns: one PREPARE_OK) and returns its id.
func prepareRaw(t *testing.T, g *gw, text string) uint32 {
	t.Helper()
	p := g.cmd(t, append([]byte{mysql.COM_STMT_PREPARE}, text...)...)
	require.Equal(t, mysql.OK_HEADER, p[0])
	return binary.LittleEndian.Uint32(p[1:5])
}

func TestExecuteLastStatementIDDenied(t *testing.T) {
	g := serveGW(t, gwOpts{})
	prepareRaw(t, g, "DO 1")
	require.Equal(t, deniedErr("werbot: unknown statement 4294967295"), errOf(t, g.cmd(t, executeCmd(0xFFFFFFFF)...)),
		"MariaDB runs the last prepared statement for this id (Ruling G10)")
	require.False(t, executed(g.db))
	c := &session{stmts: map[uint32]*stmt{0xFFFFFFFF: {}}}
	require.Nil(t, c.live(0xFFFFFFFF), "not even when a database numbered a statement so")
}

func TestTooManyPreparedStatements(t *testing.T) {
	c := &session{stmts: map[uint32]*stmt{}}
	require.True(t, c.roomFor("x"))
	for i := range uint32(maxStmts) {
		c.stmts[i] = &stmt{}
	}
	require.False(t, c.roomFor("x"), "at most 10 000 live statements")
	c = &session{stmts: map[uint32]*stmt{}, kept: maxStmtText - 1}
	require.True(t, c.roomFor("x"))
	require.False(t, c.roomFor("xx"), "at most 16 MiB of their texts")

	g := serveGW(t, gwOpts{})
	big := "SELECT '" + strings.Repeat("x", 9<<20) + "'"
	st, err := g.cli.Prepare(big)
	require.NoError(t, err)
	_, err = g.cli.Prepare(big)
	require.Equal(t, &mysql.MyError{Code: 1461, State: "42000", Message: "werbot: too many prepared statements"}, unwrapMy(t, err))
	require.NoError(t, st.Close())
	_, err = g.cli.Prepare(big)
	require.NoError(t, err, "a closed statement frees its room")
}

func TestResetConnectionHuman(t *testing.T) {
	g := serveGW(t, gwOpts{})
	id := prepareRaw(t, g, "DO 1")
	require.Equal(t, mysql.OK_HEADER, g.cmd(t, executeCmd(id)...)[0])
	require.Equal(t, mysql.OK_HEADER, g.cmd(t, mysql.COM_RESET_CONNECTION)[0])
	require.True(t, sent(g.db, "COMMAND 0x1f"), "a person's reset reaches the database")
	require.Equal(t, deniedErr("werbot: unknown statement "+strconv.Itoa(int(id))), errOf(t, g.cmd(t, executeCmd(id)...)),
		"a reset drops every statement")
}

func TestResetConnectionHumanRereadsLexing(t *testing.T) {
	g := serveGW(t, gwOpts{})
	require.Equal(t, 1, count(g.db, lexingQuery))
	require.Equal(t, mysql.OK_HEADER, g.cmd(t, mysql.COM_RESET_CONNECTION)[0])
	require.NoError(t, g.cli.Ping()) // the read follows the reply: the next command waits for it
	require.Equal(t, 2, count(g.db, lexingQuery), "a reset reads the lexing state again (Ruling G8)")
}
