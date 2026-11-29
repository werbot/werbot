package mysqlconnector

import (
	"bufio"
	"errors"
	"net"
	"testing"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// rootExec runs each query on c, the stand's root session.
func rootExec(t *testing.T, c *client.Conn, queries ...string) {
	t.Helper()
	for _, q := range queries {
		_, err := c.Execute(q)
		require.NoError(t, err, q)
	}
}

// loginErr is the error of a login to d as werbot, nil when it succeeds.
func loginErr(d standDB) error {
	c, err := client.Connect(d.addr(), "werbot", standPassword, "app")
	if err == nil {
		_ = c.Close()
	}
	return err
}

// TestProbeDoesNotBlockHost: with max_connect_errors 3, handshakes cut after
// the greeting block the gateway's host (the control); ten probes do not,
// and a TLS-misconfigured resource (a CA that does not verify the server)
// never blocks the host: the probe never uses TLS (Ruling T10-b).
func TestProbeDoesNotBlockHost(t *testing.T) {
	d := mysqlStand(t)
	root := d.root(t) // opened before any block: the cleanup needs it
	old := value(t, root, "SELECT @@GLOBAL.max_connect_errors")
	const unblock = "TRUNCATE TABLE performance_schema.host_cache"
	rootExec(t, root, "SET GLOBAL max_connect_errors = 3", unblock)
	t.Cleanup(func() { rootExec(t, root, "SET GLOBAL max_connect_errors = "+old, unblock) })

	for range 4 {
		nc, err := net.Dial("tcp", d.addr())
		require.NoError(t, err)
		_, _, err = readPacket(bufio.NewReader(nc), nil)
		require.NoError(t, err, "the greeting")
		require.NoError(t, nc.Close())
	}
	me, ok := errors.AsType[*mysql.MyError](loginErr(d))
	require.True(t, ok, "the control blocks the host")
	require.Equal(t, uint16(mysql.ER_HOST_IS_BLOCKED), me.Code)
	rootExec(t, root, unblock)

	probes := func(t *testing.T, cfg *mysqlv1.Config, check func(error)) {
		rootExec(t, root, unblock)
		for range 10 {
			check(Connector{}.Probe(t.Context(), gateway.Resource{Name: "mysql-stand", Config: marshal(t, cfg)}, tcpDial))
		}
		require.NoError(t, loginErr(d), "the probes did not block the host")
	}
	t.Run("handshake", func(t *testing.T) {
		probes(t, d.config(t, "werbot"), func(err error) { require.NoError(t, err) })
	})
	t.Run("tls misconfigured", func(t *testing.T) {
		cfg := d.config(t, "werbot")
		cfg.CaPem = foreignCA(t)
		probes(t, cfg, func(err error) { require.NoError(t, err) })
	})
}

// TestBuiltinSpellingsCallStoredFunctions: a keyword built-in spelled as a
// plain call (backticked, a space before "(") calls the stored function of
// that name in the session's database, so the classifier calls it opaque
// (Ruling T2-I3); another built-in stays built-in either way.
func TestBuiltinSpellingsCallStoredFunctions(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		root := d.root(t)
		rootExec(t, root, "CREATE FUNCTION app.now() RETURNS INT DETERMINISTIC RETURN 42",
			"CREATE FUNCTION app.abs(x INT) RETURNS INT DETERMINISTIC RETURN 43")
		t.Cleanup(func() { rootExec(t, root, "DROP FUNCTION app.now", "DROP FUNCTION app.abs") })
		c := d.direct(t, "werbot", standPassword)
		for _, q := range []string{"SELECT `now`()", "SELECT NOW ()", "SELECT now\n()"} {
			require.Equal(t, "42", value(t, c, q), "%q calls app.now()", q)
			require.Contains(t, sqlclass.Classify(sqlclass.MySQL, q, sqlclass.Options{}).Classes, shellclass.Opaque, q)
		}
		require.NotEqual(t, "42", value(t, c, "SELECT now()"), "the built-in")
		for _, q := range []string{"SELECT `abs`(-1)", "SELECT abs (-1)"} {
			require.Equal(t, "1", value(t, c, q), "%q is the built-in", q)
		}
	})
}

// TestDynamicSQLChangesDatabase: MariaDB's dynamic SQL and prepared USE
// change the session's database (MySQL refuses USE in a prepared
// statement); the gateway reads its database again after them (Ruling
// T10-c), and with allowed_databases the dynamic texts are opaque and
// refused.
func TestDynamicSQLChangesDatabase(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		root := d.root(t)
		prepared := []string{"PREPARE s FROM 'USE mysql'", "EXECUTE s"}
		if d.maria {
			rootExec(t, root, "EXECUTE IMMEDIATE 'USE mysql'")
			require.Equal(t, "mysql", value(t, root, "SELECT DATABASE()"))
			rootExec(t, root, "USE app")
			rootExec(t, root, prepared...)
			require.Equal(t, "mysql", value(t, root, "SELECT DATABASE()"))
		} else {
			_, err := root.Execute(prepared[0])
			me, ok := errors.AsType[*mysql.MyError](err)
			require.True(t, ok, err)
			require.Equal(t, uint16(mysql.ER_UNSUPPORTED_PS), me.Code)
		}

		cfg := d.config(t, "werbot")
		cfg.AllowedDatabases = []string{"app"}
		c, err := listenGW(t, cfg, passwordSecret(standPassword), gateway.SessionHooks{}).connect(t)
		require.NoError(t, err)
		for _, q := range append([]string{"EXECUTE IMMEDIATE 'USE mysql'"}, prepared...) {
			_, err := c.Execute(q)
			require.Equal(t, deniedErr("werbot: database check unavailable: opaque query"), unwrapMy(t, err), q)
		}
		require.Equal(t, "app", value(t, c, "SELECT DATABASE()"))
		if d.maria {
			followsUse(t, d)
		}
	})
}

// followsUse: through the gateway, a person's MariaDB session moved by
// dynamic SQL or a prepared USE is checked in the database it is in.
func followsUse(t *testing.T, d standDB) {
	t.Helper()
	pdp := &connectortest.PDP{TextDependent: true} // no decision cache: every operation reaches the PDP
	c, err := listenGW(t, d.config(t, "werbot"), passwordSecret(standPassword), gateway.SessionHooks{PDP: pdp}).connect(t)
	require.NoError(t, err)
	moves := map[string]func() error{
		"EXECUTE IMMEDIATE": func() error { _, err := c.Execute("EXECUTE IMMEDIATE 'USE information_schema'"); return err },
		"PREPARE, EXECUTE": func() error {
			if _, err := c.Execute("PREPARE s FROM 'USE information_schema'"); err != nil {
				return err
			}
			_, err := c.Execute("EXECUTE s")
			return err
		},
		"COM_STMT_EXECUTE": func() error {
			st, err := c.Prepare("USE information_schema")
			if err != nil {
				return err
			}
			defer st.Close() //nolint:errcheck // test statement
			_, err = st.Execute()
			return err
		},
	}
	for name, move := range moves {
		require.NoError(t, c.UseDB("app"))
		require.NoError(t, move(), name)
		require.Equal(t, "information_schema", value(t, c, "SELECT DATABASE()"), name)
		require.Equal(t, "information_schema", pdp.Last(t).DBName, "%s: Op.DB follows the database", name)
	}
}
