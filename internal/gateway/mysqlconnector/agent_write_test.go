package mysqlconnector

import (
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

func TestAgentWriteUsesWriteSecret(t *testing.T) {
	const other = "werbot-write-secret-41d9"
	g, _, w := agentGW(t, agentOpts{})
	w.pw = other // not the database's password: only the session's own would log in
	_, err := g.cli.Execute("DELETE FROM t")
	me := unwrapMy(t, err)
	require.Equal(t, uint16(mysql.ER_ACCESS_DENIED_ERROR), me.Code, "the side login uses the released credential")
	require.True(t, strings.HasPrefix(me.Message, "werbot: connection to mysql-test failed"), me.Message)
	if strings.Contains(me.Message, other) || strings.Contains(me.Message, marker) {
		t.Fatal("the refusal carries a credential")
	}
	require.False(t, g.db.Logins()[1].OK)
	require.False(t, sent(g.db, "DELETE FROM t"))
}

func TestApprovedWriteMasked(t *testing.T) {
	const text = "SELECT c FROM t FOR UPDATE"
	g, _, w := agentGW(t, agentOpts{db: mysqltest.Options{Rows: 1, RowWidth: 3, Errors: map[string]*mysql.MyError{
		"DELETE FROM xxx": {Code: 1146, State: "42S02", Message: "Table 'xxx' doesn't exist"}}}, mask: maskX})
	r, err := g.cli.Execute(text)
	require.NoError(t, err)
	v, err := r.GetString(0, 0)
	require.NoError(t, err)
	require.Equal(t, "[masked]", v, "the approved write's rows are masked")
	_, err = g.cli.Execute("DELETE FROM xxx")
	require.Equal(t, "Table '[masked]' doesn't exist", unwrapMy(t, err).Message, "and its errors")
	require.Len(t, w.calls(), 2)
	e := g.entries(t)
	require.Equal(t, int64(len("[masked]")+1), entryOf(t, e, "query", text).Bytes)
	require.Equal(t, "1146 (42S02): Table 'xxx' doesn't exist", entryOf(t, e, "query", "DELETE FROM xxx").Error)
}

func TestAgentLongRowKilled(t *testing.T) {
	g, _, _ := agentGW(t, agentOpts{db: mysqltest.Options{Rows: 2, RowWidth: maxPayload},
		limits: gateway.AgentLimits{MaxRows: 1000, MaxResultBytes: 1 << 30, StatementTimeout: 30 * time.Second, MaxQueries: 100}})
	_, err := g.cli.Execute("SELECT c FROM t")
	require.Equal(t, &mysql.MyError{Code: 1317, State: "70100", Message: "werbot: result truncated at 0 bytes"}, unwrapMy(t, err))
	_, err = g.cli.Execute("DO 1")
	require.NoError(t, err)
	require.True(t, sent(g.db, "KILL QUERY "+threadOf(t, g.db, 0)), "a row relay cuts kills the statement too")
}

// An agent's write of more than one statement is refused before an
// approval: the approved write runs without MULTI_STATEMENTS.
func TestAgentApprovedWriteMultiStatementRefused(t *testing.T) {
	g, a, w := agentGW(t, agentOpts{})
	_, err := g.cli.Execute("DELETE FROM t; DELETE FROM u")
	require.Equal(t, deniedErr("werbot: query denied: approved writes run one statement at a time"), unwrapMy(t, err))
	require.Empty(t, a.commands(), "no ticket for a write that cannot run")
	require.Empty(t, w.calls())
	_, err = g.cli.Execute("DELETE FROM t")
	require.NoError(t, err, "one statement is approved")
}
