package mysqlconnector

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func allowing(globs ...string) func(*mysqlv1.Config) {
	return func(c *mysqlv1.Config) { c.AllowedDatabases = globs }
}

func count(db *mysqltest.DB, q string) int {
	n := 0
	for _, s := range db.Queries() {
		if s == q {
			n++
		}
	}
	return n
}

func TestInitDBUpdatesDBName(t *testing.T) {
	pdp := &connectortest.PDP{}
	g := serveGW(t, gwOpts{cfg: allowing("app*"), hooks: gateway.SessionHooks{PDP: pdp}})
	require.NoError(t, g.cli.UseDB("app2"))
	use := pdp.Last(t)
	require.Equal(t, "USE `app2`", use.Command)
	require.Equal(t, "app", use.DBName)
	require.Equal(t, []string{"read"}, use.Classes, "a database change is a read (Ruling C7)")
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.Equal(t, "app2", pdp.Last(t).DBName)
	require.True(t, sent(g.db, "INIT_DB app2"))
	require.True(t, sent(g.db, "SELECT DATABASE()"))

	err = g.cli.UseDB("prod")
	require.Equal(t, deniedErr("werbot: database prod is not allowed"), unwrapMy(t, err))
	require.False(t, sent(g.db, "INIT_DB prod"), "refused before the database")
	_, err = g.cli.Execute("SELECT 2")
	require.NoError(t, err)
	require.Equal(t, "app2", pdp.Last(t).DBName, "the database is unchanged")

	e := g.entries(t)
	require.Equal(t, "allow", entryOf(t, e, "command", "USE `app2`").Decision)
	require.Equal(t, "deny", entryOf(t, e, "command", "USE `prod`").Decision)
	require.Equal(t, "app2", entryOf(t, e, "query", "SELECT 1").DB)
}

func TestInitDBRefreshesDatabase(t *testing.T) {
	pdp := &connectortest.PDP{}
	g := serveGW(t, gwOpts{db: mysqltest.Options{Results: map[string]*mysql.Result{"SELECT DATABASE()": mysqltest.Column("DATABASE()", "canon")}},
		hooks: gateway.SessionHooks{PDP: pdp}})
	require.NoError(t, g.cli.UseDB("Canon"))
	_, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.Equal(t, "canon", pdp.Last(t).DBName, "the database's name, not the client's spelling (Ruling G21)")
}

func TestInitDBNameEscaped(t *testing.T) {
	pdp := &connectortest.PDP{}
	g := serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}})
	require.NoError(t, g.cli.UseDB("a`b"))
	require.Equal(t, "USE `a``b`", pdp.Last(t).Command)
}

func TestUseStatementUpdatesDBName(t *testing.T) {
	pdp := &connectortest.PDP{}
	g := serveGW(t, gwOpts{cfg: allowing("app*"), hooks: gateway.SessionHooks{PDP: pdp}})
	_, err := g.cli.Execute("USE app2")
	require.NoError(t, err)
	_, err = g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.Equal(t, "app2", pdp.Last(t).DBName)
	require.True(t, sent(g.db, "SELECT DATABASE()"))
	_, err = g.cli.Execute("/* c */ USE prod")
	require.Equal(t, deniedErr("werbot: database prod is not allowed"), unwrapMy(t, err))
	require.False(t, sent(g.db, "/* c */ USE prod"))

	// without allowed_databases the database is still followed, and only a
	// text that may change it costs a round trip
	g = serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}})
	_, err = g.cli.Execute("use app3")
	require.NoError(t, err)
	_, err = g.cli.Execute("SELECT * FROM users")
	require.NoError(t, err)
	require.Equal(t, "app3", pdp.Last(t).DBName)
	require.Equal(t, 1, count(g.db, "SELECT DATABASE()"))
}

func TestQualifiedDatabaseNotAllowed(t *testing.T) {
	g := serveGW(t, gwOpts{cfg: allowing("app")})
	_, err := g.cli.Execute("SELECT * FROM prod.t")
	require.Equal(t, deniedErr("werbot: database prod is not allowed"), unwrapMy(t, err))
	require.False(t, sent(g.db, "SELECT * FROM prod.t"))
	for _, q := range []string{"SELECT * FROM information_schema.tables", "SELECT * FROM INFORMATION_SCHEMA.TABLES", "SELECT * FROM t", "SELECT * FROM app.t"} {
		_, err = g.cli.Execute(q)
		require.NoError(t, err, q)
	}
	_, err = g.cli.Execute("INSERT INTO prod.t SELECT * FROM t")
	require.Equal(t, deniedErr("werbot: database prod is not allowed"), unwrapMy(t, err))
}

func TestOpaqueTextWithAllowedDatabasesRefused(t *testing.T) {
	g := serveGW(t, gwOpts{cfg: allowing("app")})
	for _, q := range []string{"CALL prod.p()", "HANDLER t OPEN"} {
		_, err := g.cli.Execute(q)
		require.Equal(t, deniedErr("werbot: database check unavailable: opaque query"), unwrapMy(t, err), q)
		require.False(t, sent(g.db, q))
	}
}

func TestAllowedDB(t *testing.T) {
	tables := func(ts ...string) sqlclass.Result { return sqlclass.Result{Tables: ts} }
	for _, c := range []struct {
		res     sqlclass.Result
		cur     string
		allowed []string
		db      string
		ok      bool
	}{
		{tables("prod.t"), "app", nil, "", true},
		{tables("t"), "app", []string{"app"}, "", true},
		{tables("t"), "", []string{"app"}, "", true},
		{tables("app.t", "app.*"), "x", []string{"app"}, "", true},
		{tables("prod.t"), "app", []string{"app"}, "prod", false},
		{tables("t"), "prod", []string{"app"}, "prod", false},
		{tables("information_schema.tables", "Information_Schema.x"), "app", []string{"app"}, "", true},
		{tables("app.prod.t"), "app", []string{"app"}, "app.prod", false}, // a name with a dot: every split must pass
		{tables("information_schema.x.t"), "app", []string{"app"}, "information_schema.x", false},
		{sqlclass.Result{WriteTables: []string{"prod.t"}}, "app", []string{"app*"}, "prod", false},
		{tables("app2.t"), "app", []string{"app*"}, "", true},
	} {
		db, ok := allowedDB(c.res, c.cur, c.allowed)
		require.Equal(t, c.ok, ok, c)
		require.Equal(t, c.db, db, c)
	}
}

// gatedDialect classifies only once its gate opens.
type gatedDialect struct {
	gate  chan struct{}
	calls *atomic.Int32
}

func (d gatedDialect) Classify(text string, opt sqlclass.Options) sqlclass.Result {
	d.calls.Add(1)
	<-d.gate
	return sqlclass.Classify(sqlclass.MySQL, text, opt)
}

func TestNoAllowedDatabasesNoSyncClassify(t *testing.T) {
	gate, calls := make(chan struct{}), &atomic.Int32{}
	var open sync.Once
	old := sqlDialect
	sqlDialect = gatedDialect{gate: gate, calls: calls}
	t.Cleanup(func() { sqlDialect = old })
	g := serveGW(t, gwOpts{})
	t.Cleanup(func() { open.Do(func() { close(gate) }) }) // before the session ends: its querylog classifies
	text := "SELECT 'no-sync-" + uuid.NewString() + "'"
	done := make(chan error, 1)
	go func() { _, err := g.cli.Execute(text); done <- err }()
	select {
	case err := <-done:
		require.NoError(t, err, "a person without rules or allowed_databases is not classified on the way")
	case <-time.After(5 * time.Second):
		t.Fatal("the query waited for the classifier")
	}
	open.Do(func() { close(gate) })
	e := g.entries(t)
	require.Equal(t, []string{"read"}, entryOf(t, e, "query", text).Classes, "the querylog classifies later")
	require.Equal(t, int32(1), calls.Load())
}

// A database that refuses SELECT DATABASE() (an XA transaction in the IDLE
// or PREPARED state refuses every other statement) leaves the session
// database unknown and the session alive; allowed_databases then refuses
// texts until a read succeeds.
func TestDatabaseReadRefusedKeepsSession(t *testing.T) {
	xa := map[string]*mysql.MyError{"SELECT DATABASE()": {Code: mysql.ER_XAER_RMFAIL, State: "XAE07", Message: "XAER_RMFAIL"}}
	pdp := &connectortest.PDP{}
	g := serveGW(t, gwOpts{db: mysqltest.Options{Errors: xa}, hooks: gateway.SessionHooks{PDP: pdp}})
	_, err := g.cli.Execute("XA END 'x'")
	require.NoError(t, err)
	require.Equal(t, []string{"opaque"}, pdp.Last(t).Classes, "an opaque text: the session reads its database after it")
	_, err = g.cli.Execute("SELECT 1")
	require.NoError(t, err, "the session goes on")
	require.Equal(t, 1, count(g.db, "SELECT DATABASE()"))

	g = serveGW(t, gwOpts{db: mysqltest.Options{Errors: xa}, cfg: allowing("app*")})
	_, err = g.cli.Execute("USE app2")
	require.NoError(t, err)
	_, err = g.cli.Execute("SELECT 1")
	require.Equal(t, deniedErr("werbot: database check unavailable: session database unknown"), unwrapMy(t, err))
	require.False(t, sent(g.db, "SELECT 1"))
}
