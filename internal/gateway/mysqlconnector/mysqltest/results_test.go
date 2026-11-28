package mysqltest

import (
	"testing"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"
)

// TestResultsOutsidePool: the fake's answers build after go-mysql's pool
// holds resultsets of other column types, which the client closed.
func TestResultsOutsidePool(t *testing.T) {
	db := Start(t, Options{User: "a", Password: "p", Rows: 2, RowWidth: 3,
		Results: map[string]*mysql.Result{"SELECT n": build([]string{"n", "z"}, [][]any{{"v", nil}}, false)}})
	c, err := client.Connect(db.Addr, "a", "p", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	for range 50 { // closed results of an integer column go back to the pool
		rs, err := mysql.BuildSimpleTextResultset([]string{"i"}, [][]any{{int64(1)}})
		require.NoError(t, err)
		mysql.NewResult(rs).Close()
	}
	for _, q := range []string{"SELECT DATABASE()", "SELECT c FROM t", "SELECT n"} {
		r, err := c.Execute(q)
		require.NoError(t, err, q)
		r.Close()
	}
	r, err := c.Execute("SELECT n")
	require.NoError(t, err)
	v, err := r.GetString(0, 0)
	require.NoError(t, err)
	require.Equal(t, "v", v)
	null, err := r.IsNull(0, 1)
	require.NoError(t, err)
	require.True(t, null, "a value that is not a string is NULL")

	st, err := c.Prepare("SELECT c FROM t")
	require.NoError(t, err)
	r, err = st.Execute()
	require.NoError(t, err)
	v, err = r.GetString(1, 0)
	require.NoError(t, err)
	require.Equal(t, "xxx", v, "the binary rows")
}
