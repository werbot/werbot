package mysqlconnector

import (
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// movedDB is a fake database whose session database reads "moved", as after
// a USE the gateway did not see.
func movedDB() mysqltest.Options {
	return mysqltest.Options{Results: map[string]*mysql.Result{"SELECT DATABASE()": mysqltest.Column("DATABASE()", "moved")}}
}

// TestDynamicSQLRefreshesDatabase: MariaDB runs USE in dynamic SQL and in
// a prepared statement, so after such a text or an executed opaque one the
// session reads its database again (Ruling T10-c).
func TestDynamicSQLRefreshesDatabase(t *testing.T) {
	g := serveGW(t, gwOpts{db: movedDB()}) // a person without rules: no classification on the way
	for i, q := range []string{"EXECUTE s", "execute immediate concat('US', 'E x')"} {
		_, err := g.cli.Execute(q)
		require.NoError(t, err)
		require.NoError(t, g.cli.Ping()) // the read follows the reply: the next command waits for it
		require.Equal(t, i+1, count(g.db, "SELECT DATABASE()"), q)
	}
	st, err := g.cli.Prepare("USE x")
	require.NoError(t, err)
	_, err = st.Execute()
	require.NoError(t, err)
	require.NoError(t, g.cli.Ping())
	require.Equal(t, 3, count(g.db, "SELECT DATABASE()"), "an executed prepared USE")
	_, err = g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.NoError(t, g.cli.Ping())
	require.Equal(t, 3, count(g.db, "SELECT DATABASE()"), "other texts cost no round trip")

	pdp := &connectortest.PDP{}
	g = serveGW(t, gwOpts{db: movedDB(), hooks: gateway.SessionHooks{PDP: pdp}})
	_, err = g.cli.Execute("CALL p()") // opaque, without a database word
	require.NoError(t, err)
	_, err = g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.Equal(t, "moved", pdp.Last(t).DBName, "the querylog and Op.DB follow the database")
}
