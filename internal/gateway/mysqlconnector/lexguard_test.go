package mysqlconnector

import (
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

func TestUnsafeLexingSessionIsOpaque(t *testing.T) {
	for _, o := range []mysqltest.Options{{Charset: "gbk"}, {SQLMode: "NO_BACKSLASH_ESCAPES"}, {SQLMode: "ANSI"}} {
		pdp := &connectortest.PDP{}
		g := serveGW(t, gwOpts{db: o, hooks: gateway.SessionHooks{PDP: pdp}})
		_, err := g.cli.Execute("SELECT 1")
		require.NoError(t, err)
		require.Equal(t, []string{"opaque"}, pdp.Last(t).Classes, o)
		_, err = g.cli.Prepare("SELECT 2")
		require.NoError(t, err)
		require.Equal(t, []string{"opaque"}, pdp.Last(t).Classes, o)
		require.NoError(t, g.cli.UseDB("app2"))
		require.Equal(t, []string{"opaque"}, pdp.Last(t).Classes, "every operation while unsafe (Ruling G1)")
	}
}

func TestLexingReadRefusedIsUnsafe(t *testing.T) {
	pdp := &connectortest.PDP{}
	g := serveGW(t, gwOpts{db: mysqltest.Options{Errors: map[string]*mysql.MyError{lexingQuery: {Code: 1142, State: "42000", Message: "no"}}},
		hooks: gateway.SessionHooks{PDP: pdp}})
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.Equal(t, []string{"opaque"}, pdp.Last(t).Classes, "a state the session cannot read is unsafe")
}

func TestUnsafeLexingWithAllowedDatabasesRefused(t *testing.T) {
	g := serveGW(t, gwOpts{db: mysqltest.Options{SQLMode: "NO_BACKSLASH_ESCAPES"}, cfg: allowing("app*")})
	unavailable := deniedErr("werbot: database check unavailable: unsupported sql_mode or character set")
	_, err := g.cli.Execute("SELECT 1")
	require.Equal(t, unavailable, unwrapMy(t, err))
	_, err = g.cli.Prepare("SELECT 1")
	require.Equal(t, unavailable, unwrapMy(t, err))
	require.False(t, sent(g.db, "SELECT 1"))
	require.False(t, sent(g.db, "PREPARE SELECT 1"))
	require.NoError(t, g.cli.UseDB("app2"), "a database change by name still works (Ruling O1)")
}

func TestLexingSetRereadsState(t *testing.T) {
	g := serveGW(t, gwOpts{})
	require.Equal(t, 1, count(g.db, lexingQuery), "read at connect")
	n := 1
	for _, q := range []string{"SET NAMES utf8mb4", "SET sql_mode = ''", "SET CHARACTER SET latin1", "SET CHARSET latin1", "set @@session.character_set_client = 'utf8'"} {
		_, err := g.cli.Execute(q)
		require.NoError(t, err, q)
		require.NoError(t, g.cli.Ping()) // the read follows the reply: the next command waits for it
		n++
		require.Equal(t, n, count(g.db, lexingQuery), q)
	}
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.Equal(t, n, count(g.db, lexingQuery), "other texts cost no round trip")

	// an opaque text may change the lexing too (EXECUTE of a SQL prepared SET)
	g = serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: &connectortest.PDP{}}})
	_, err = g.cli.Execute("EXECUTE s")
	require.NoError(t, err)
	require.NoError(t, g.cli.Ping())
	require.Equal(t, 2, count(g.db, lexingQuery))
}

// A statement prepared while the session lexed unsafely stays opaque at
// every execute, also once the session lexes safely again: the database
// prepared its text under the unsafe lexing.
func TestStatementPreparedUnderUnsafeLexingStaysOpaque(t *testing.T) {
	pdp := &connectortest.PDP{TextDependent: true}
	g := serveGW(t, gwOpts{db: mysqltest.Options{SQLMode: "NO_BACKSLASH_ESCAPES"}, hooks: gateway.SessionHooks{PDP: pdp}})
	st, err := g.cli.Prepare("SELECT c FROM t")
	require.NoError(t, err)
	_, err = g.cli.Execute("SET sql_mode = 'STRICT_TRANS_TABLES'")
	require.NoError(t, err)
	_, err = g.cli.Execute("SELECT c FROM t")
	require.NoError(t, err)
	require.Equal(t, []string{"read"}, pdp.Last(t).Classes, "the session lexes safely again")
	for range 2 {
		_, err = st.Execute()
		require.NoError(t, err)
		require.Equal(t, []string{"opaque"}, pdp.Last(t).Classes, "prepared under the unsafe lexing")
	}
}

// The login reads the session's database with the lexing state: names match
// the database's spelling of it, not the client's (lower_case_table_names).
func TestLoginDatabaseServerSpelling(t *testing.T) {
	pdp := &connectortest.PDP{TextDependent: true}
	g := serveGW(t, gwOpts{clientDB: "PROD", hooks: gateway.SessionHooks{PDP: pdp},
		db:  mysqltest.Options{Results: map[string]*mysql.Result{lexingQuery: lexingRow(t, "prod")}},
		cfg: func(c *mysqlv1.Config) { c.SecretTables = []string{"prod.t"} }})
	_, err := g.cli.Execute("SELECT c FROM t")
	require.NoError(t, err)
	require.Equal(t, "prod", pdp.Last(t).DBName)
	require.Equal(t, []string{"read", "secrets"}, pdp.Last(t).Classes, "t is prod.t")
	require.Equal(t, 1, count(g.db, lexingQuery), "no extra round trip")
	require.Zero(t, count(g.db, "SELECT DATABASE()"))
}

// lexingRow is a lexing read's answer with a safe state and database db.
func lexingRow(t *testing.T, db string) *mysql.Result {
	t.Helper()
	rs, err := mysql.BuildSimpleTextResultset([]string{"sql_mode", "charset", "db"}, [][]any{{"STRICT_TRANS_TABLES", "utf8mb4", db}})
	require.NoError(t, err)
	return mysql.NewResult(rs)
}
