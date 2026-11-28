package mysqlconnector

import (
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

func TestUnsafeLexing(t *testing.T) {
	for _, c := range []struct {
		mode, charset string
		unsafe        bool
	}{
		{"STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION", "utf8mb4", false},
		{"", "latin1", false},
		{"ONLY_FULL_GROUP_BY", "binary", false},
		{"NO_BACKSLASH_ESCAPES", "utf8mb4", true},
		{"strict_trans_tables,no_backslash_escapes", "utf8mb4", true},
		{"REAL_AS_FLOAT,PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,ONLY_FULL_GROUP_BY,ANSI", "utf8mb4", true},
		{"ANSI_QUOTES", "utf8mb4", true},
		{"ORACLE", "utf8mb4", true},
		{"MSSQL", "utf8mb4", true},
		{"DB2", "utf8mb4", true},
		{"POSTGRESQL", "utf8mb4", true},
		{"MAXDB", "utf8mb4", true},
		{"", "big5", true},
		{"", "cp932", true},
		{"", "GBK", true},
		{"", "gb18030", true},
		{"", "sjis", true},
	} {
		require.Equal(t, c.unsafe, unsafeLexing(c.mode, c.charset), c)
	}
}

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
		unsafe, err := d.lexingUnsafe()
		require.NoError(t, err)
		require.Equal(t, c.unsafe, unsafe, c.o)
		require.Equal(t, []string{lexingQuery}, db.Queries())
		// the reply is read whole: the connection takes the next query
		require.NoError(t, d.agentSetup(0))
	}

	db := startDB(t, mysqltest.Options{Errors: map[string]*mysql.MyError{lexingQuery: {Code: 1146, State: "42S02", Message: "no"}}})
	cl, err := dialTest(t, testSession(), configOf(t, db), dbLogin{})
	require.NoError(t, err)
	unsafe, err := newDBSide(cl).lexingUnsafe()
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
