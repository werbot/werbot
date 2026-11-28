package mysqlconnector

import (
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

func TestUnsafeLexingSessionIsOpaque(t *testing.T) {
	for _, o := range []mysqltest.Options{{Charset: "gbk"}, {SQLMode: "NO_BACKSLASH_ESCAPES"}, {SQLMode: "ANSI"}} {
		pdp := &testPDP{}
		g := serveGW(t, gwOpts{db: o, hooks: gateway.SessionHooks{PDP: pdp}})
		_, err := g.cli.Execute("SELECT 1")
		require.NoError(t, err)
		require.Equal(t, []string{"opaque"}, pdp.last(t).Classes, o)
		_, err = g.cli.Prepare("SELECT 2")
		require.NoError(t, err)
		require.Equal(t, []string{"opaque"}, pdp.last(t).Classes, o)
		require.NoError(t, g.cli.UseDB("app2"))
		require.Equal(t, []string{"opaque"}, pdp.last(t).Classes, "every operation while unsafe (Ruling G1)")
	}
}

func TestLexingReadRefusedIsUnsafe(t *testing.T) {
	pdp := &testPDP{}
	g := serveGW(t, gwOpts{db: mysqltest.Options{Errors: map[string]*mysql.MyError{lexingQuery: {Code: 1142, State: "42000", Message: "no"}}},
		hooks: gateway.SessionHooks{PDP: pdp}})
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.Equal(t, []string{"opaque"}, pdp.last(t).Classes, "a state the session cannot read is unsafe")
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
	g = serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: &testPDP{}}})
	_, err = g.cli.Execute("EXECUTE s")
	require.NoError(t, err)
	require.NoError(t, g.cli.Ping())
	require.Equal(t, 2, count(g.db, lexingQuery))
}
