package mysqlconnector

import (
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

func TestLexingStateRead(t *testing.T) {
	for _, c := range []struct {
		o      mysqltest.Options
		unsafe bool
	}{
		{mysqltest.Options{}, false},
		{mysqltest.Options{SQLMode: "NO_BACKSLASH_ESCAPES"}, true},
		{mysqltest.Options{SQLMode: "ANSI_QUOTES,STRICT_TRANS_TABLES"}, true},
		{mysqltest.Options{Charset: "gbk"}, true},
		{mysqltest.Options{Charset: "latin1"}, false},
	} {
		db := startDB(t, c.o)
		cl, err := dialTest(t, testSession(), configOf(t, db), dbLogin{})
		require.NoError(t, err)
		d := newDBSide(cl)
		unsafe, name, err := d.lexing()
		require.NoError(t, err)
		require.Equal(t, c.unsafe, unsafe, c.o)
		require.Empty(t, name, "no database")
		require.Equal(t, []string{lexingQuery}, db.Queries())
		// the reply is read whole: the connection takes the next query
		require.NoError(t, d.agentSetup(0))
	}

	db := startDB(t, mysqltest.Options{Errors: map[string]*mysql.MyError{lexingQuery: {Code: 1146, State: "42S02", Message: "no"}}})
	cl, err := dialTest(t, testSession(), configOf(t, db), dbLogin{})
	require.NoError(t, err)
	unsafe, _, err := newDBSide(cl).lexing()
	require.Error(t, err)
	require.True(t, unsafe, "an unread state is unsafe")
}

func TestDBSideRow(t *testing.T) {
	db := startDB(t, mysqltest.Options{})
	cl, err := dialTest(t, testSession(), configOf(t, db), dbLogin{})
	require.NoError(t, err)
	d := newDBSide(cl)
	row, err := d.row("SELECT DATABASE()")
	require.NoError(t, err)
	require.Empty(t, row, "NULL is no value")
	require.NoError(t, d.query("USE `app2`", nil))
	row, err = d.row("SELECT DATABASE()")
	require.NoError(t, err)
	require.Equal(t, []string{"app2"}, row)
	_, err = d.row("DO 1")
	require.EqualError(t, err, "mysql: no row")
}
