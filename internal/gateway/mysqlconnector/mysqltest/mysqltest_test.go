package mysqltest

import (
	"testing"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"
)

func TestFakeDatabase(t *testing.T) {
	grants, err := mysql.BuildSimpleTextResultset([]string{"Grants"}, [][]any{{"GRANT USAGE ON *.* TO `a`@`%`"}})
	require.NoError(t, err)
	db := Start(t, Options{User: "a", Password: "p", Rows: 2, RowWidth: 3, Results: map[string]*mysql.Result{"SHOW GRANTS": mysql.NewResult(grants)}})
	c, err := client.Connect(db.Addr, "a", "p", "app")
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	r, err := c.Execute("SELECT c FROM t")
	require.NoError(t, err)
	require.Len(t, r.Values, 2)
	v, err := r.GetString(1, 0)
	require.NoError(t, err)
	require.Equal(t, "xxx", v)

	r, err = c.Execute("SELECT c FROM t WHERE id = ?", 1)
	require.NoError(t, err)
	require.Len(t, r.Values, 2)

	r, err = c.Execute("SHOW GRANTS")
	require.NoError(t, err)
	v, err = r.GetString(0, 0)
	require.NoError(t, err)
	require.Equal(t, "GRANT USAGE ON *.* TO `a`@`%`", v)

	r, err = c.Execute("SELECT DATABASE()")
	require.NoError(t, err)
	v, err = r.GetString(0, 0)
	require.NoError(t, err)
	require.Equal(t, "app", v)

	_, err = c.Execute("LOAD DATA LOCAL INFILE 'f' INTO TABLE t")
	require.ErrorIs(t, err, mysql.ErrMalformPacket, "the database asks for a client file")

	require.Equal(t, []string{"SELECT c FROM t", "PREPARE SELECT c FROM t WHERE id = ?", "EXECUTE SELECT c FROM t WHERE id = ?",
		"SHOW GRANTS", "SELECT DATABASE()", "LOAD DATA LOCAL INFILE 'f' INTO TABLE t"}, db.Queries())
	l := db.Logins()
	require.Len(t, l, 1)
	require.Equal(t, []any{"a", "app", true, false}, []any{l[0].User, l[0].DB, l[0].OK, l[0].EmptyAuth})

	_, err = client.Connect(db.Addr, "other", "", "")
	require.Error(t, err)
	l = db.Logins()
	require.Equal(t, []any{"other", false, true}, []any{l[1].User, l[1].OK, l[1].EmptyAuth})
	require.Equal(t, 2, db.Conns())
}
