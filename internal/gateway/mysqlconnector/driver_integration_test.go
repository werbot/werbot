package mysqlconnector

import (
	"database/sql"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	driver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// driverDB is a go-sql-driver pool on cfg: prepared statements on the
// server (interpolateParams false), multiStatements on.
func driverDB(t *testing.T, cfg *driver.Config) *sql.DB {
	t.Helper()
	cfg.DBName, cfg.MultiStatements, cfg.InterpolateParams = "app", true, false
	cn, err := driver.NewConnector(cfg)
	require.NoError(t, err)
	db := sql.OpenDB(cn)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// throughGW is a go-sql-driver pool on the gateway, with hooks, in front of
// d's database app as werbot.
func throughGW(t *testing.T, d standDB, hooks gateway.SessionHooks, edit func(*driver.Config)) *sql.DB {
	t.Helper()
	g := listenGW(t, d.config(t, "werbot"), passwordSecret(standPassword), hooks)
	cfg := driver.NewConfig()
	cfg.User, cfg.Net, cfg.Addr = "anyone", "tcp", g.addr
	if edit != nil {
		edit(cfg)
	}
	return driverDB(t, cfg)
}

// driverRun runs prepared SELECT and INSERT and a rolled back transaction
// on db and returns what it read.
func driverRun(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var out []string
	read := func(q string, args ...any) {
		var v string
		require.NoError(t, db.QueryRow(q, args...).Scan(&v), q)
		out = append(out, v)
	}
	read("SELECT note FROM t WHERE id = ?", 2)
	_, err := db.Exec("INSERT INTO t VALUES (?, ?)", 100, "inserted")
	require.NoError(t, err)
	read("SELECT note FROM t WHERE id = ?", 100)
	_, err = db.Exec("DELETE FROM t WHERE id = ?", 100)
	require.NoError(t, err)

	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.Exec("INSERT INTO t VALUES (?, ?)", 101, "rolled back")
	require.NoError(t, err)
	var n string
	require.NoError(t, tx.QueryRow("SELECT count(*) FROM t").Scan(&n))
	out = append(out, n)
	require.NoError(t, tx.Rollback())
	read("SELECT count(*) FROM t")
	return out
}

// multiRun reads the result sets of a multi-statement text on db.
func multiRun(db *sql.DB) ([]string, error) {
	rows, err := db.Query("SELECT 1; SELECT 2")
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // read only
	var out []string
	for more := true; more; more = rows.NextResultSet() {
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			out = append(out, v)
		}
	}
	return out, rows.Err()
}

func TestDriverPreparedAndMulti(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		cfg := driver.NewConfig()
		cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.TLS = "werbot", standPassword, "tcp", d.addr(), standTLSConfig(t)
		direct, gw := driverDB(t, cfg), throughGW(t, d, gateway.SessionHooks{}, nil)
		want := driverRun(t, direct)
		require.Equal(t, []string{"b", "inserted", "4", "3"}, want, "the direct connection")
		require.Equal(t, want, driverRun(t, gw), "the results as over a direct connection")

		t.Run("multiStatements", func(t *testing.T) {
			want, err := multiRun(direct)
			require.NoError(t, err)
			require.Equal(t, []string{"1", "2"}, want, "the direct connection")
			got, err := multiRun(gw)
			require.NoError(t, err)
			require.Equal(t, want, got)

			// the text is checked whole: a denied statement refuses all of it
			denying := throughGW(t, d, gateway.SessionHooks{PDP: &connectortest.PDP{Rule: noDestructive}}, nil)
			_, err = denying.Exec("SELECT 1; DROP TABLE t")
			me, ok := errors.AsType[*driver.MySQLError](err)
			require.True(t, ok, err)
			require.Equal(t, [2]any{uint16(mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR), "werbot: query denied: no destructive"},
				[2]any{me.Number, me.Message})
			require.Equal(t, "3", value(t, d.direct(t, "werbot", standPassword), "SELECT count(*) FROM t"), "the table is there")
		})
	})
}

// noDestructive denies a person's destructive operations.
func noDestructive(r gateway.AccessRequest) gateway.Decision {
	if slices.Contains(r.Classes, "destructive") {
		return gateway.Decision{Message: "no destructive", Reasons: []string{"rule:r"}}
	}
	return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
}

func TestLoadDataLocalRejected(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		var read atomic.Bool
		name := "werbot-load-" + d.name
		driver.RegisterReaderHandler(name, func() io.Reader { read.Store(true); return strings.NewReader("9\tz\n") })
		t.Cleanup(func() { driver.DeregisterReaderHandler(name) })
		db := throughGW(t, d, gateway.SessionHooks{}, func(c *driver.Config) { c.AllowAllFiles = true })
		_, err := db.Exec("LOAD DATA LOCAL INFILE 'Reader::" + name + "' INTO TABLE t")
		require.Error(t, err)
		require.False(t, read.Load(), "no client file is read")
		require.Equal(t, "3", value(t, d.direct(t, "werbot", standPassword), "SELECT count(*) FROM t"), "the table is unchanged")
	})
}

func TestKillQueryThroughGateway(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		g := listenGW(t, d.config(t, "werbot"), passwordSecret(standPassword), gateway.SessionHooks{})
		a, err := g.connect(t)
		require.NoError(t, err)
		b, err := g.connect(t)
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { _, err := a.Execute("SELECT SLEEP(30) FROM t"); done <- err }()
		root := d.root(t)
		require.Eventually(t, func() bool { // the query is running
			r, err := root.Execute("SELECT count(*) FROM information_schema.PROCESSLIST WHERE INFO LIKE 'SELECT SLEEP(30)%'")
			if err != nil {
				return false
			}
			defer r.Close()
			n, err := r.GetInt(0, 0)
			return err == nil && n == 1
		}, 5*time.Second, 10*time.Millisecond)
		_, err = b.Execute("KILL QUERY " + strconv.FormatUint(uint64(a.GetConnectionID()), 10))
		require.NoError(t, err, "the gateway's id of a names a's database thread")
		select {
		case err := <-done:
			me, ok := errors.AsType[*mysql.MyError](err)
			require.True(t, ok, err)
			require.Equal(t, uint16(mysql.ER_QUERY_INTERRUPTED), me.Code)
		case <-time.After(2 * time.Second):
			t.Fatal("the query was not killed within 2s")
		}
		require.Equal(t, "1", value(t, a, "SELECT 1"), "the session goes on")
	})
}
