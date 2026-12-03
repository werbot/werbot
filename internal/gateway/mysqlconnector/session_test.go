package mysqlconnector

import (
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

func TestQueryAllowed(t *testing.T) {
	pdp := &connectortest.PDP{}
	g := serveGW(t, gwOpts{db: mysqltest.Options{Rows: 1, RowWidth: 3}, hooks: gateway.SessionHooks{PDP: pdp}})
	r, err := g.cli.Execute("SELECT 1")
	require.NoError(t, err)
	require.Equal(t, 1, r.RowNumber())
	req := pdp.Last(t)
	require.Equal(t, "mysql.query", req.Action)
	require.Equal(t, "SELECT 1", req.Command)
	require.Equal(t, "app", req.DBName)
	require.Equal(t, []string{"read"}, req.Classes)

	e := g.entries(t)
	require.Len(t, e, 1)
	require.Equal(t, "query", e[0].Kind)
	require.Equal(t, "SELECT 1", e[0].Text)
	require.Equal(t, "allow", e[0].Decision)
	require.Equal(t, "app", e[0].DB)
	require.Equal(t, []string{"read"}, e[0].Classes)
	require.Equal(t, []string{"binding:b"}, e[0].PolicyIDs)
	require.Equal(t, int64(1), e[0].Rows)
	require.Positive(t, e[0].Bytes)
	require.Empty(t, e[0].Error)
}

// noWrites allows reads and denies the rest with "no writes".
func noWrites(r gateway.AccessRequest) gateway.Decision {
	if slices.Equal(r.Classes, []string{"read"}) {
		return gateway.Decision{Allow: true}
	}
	return gateway.Decision{Message: "no writes", Reasons: []string{"command:d"}}
}

func TestQueryDeniedERR1227(t *testing.T) {
	pdp := &connectortest.PDP{Rule: noWrites}
	g := serveGW(t, gwOpts{db: mysqltest.Options{Rows: 1}, hooks: gateway.SessionHooks{PDP: pdp}})
	_, err := g.cli.Execute("INSERT INTO t VALUES (1)")
	require.Equal(t, deniedErr("werbot: query denied: no writes"), unwrapMy(t, err))
	require.False(t, sent(g.db, "INSERT INTO t VALUES (1)"), "the database never gets a denied text")
	_, err = g.cli.Execute("SELECT 1")
	require.NoError(t, err, "the session goes on")

	e := g.entries(t)
	require.Len(t, e, 2)
	require.Equal(t, "deny", e[0].Decision)
	require.Equal(t, "INSERT INTO t VALUES (1)", e[0].Text)
	require.Equal(t, []string{"command:d"}, e[0].PolicyIDs)
	require.Equal(t, "1227 (42000): werbot: query denied: no writes", e[0].Error)
	require.Equal(t, "allow", e[1].Decision)
}

func TestApprovalObligationRefused(t *testing.T) {
	pdp := &connectortest.PDP{Rule: func(r gateway.AccessRequest) gateway.Decision {
		if strings.HasPrefix(r.Command, "DELETE") {
			return gateway.Decision{Obligations: []string{gateway.ObligationApproval}}
		}
		return gateway.Decision{Allow: true}
	}}
	g := serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}})
	_, err := g.cli.Execute("DELETE FROM t")
	require.Equal(t, deniedErr("werbot: query denied: approval unavailable, try again later"), unwrapMy(t, err))
	require.False(t, sent(g.db, "DELETE FROM t"))
}

func TestDatabaseErrorLogged(t *testing.T) {
	g := serveGW(t, gwOpts{db: mysqltest.Options{Errors: map[string]*mysql.MyError{
		"SELECT x": {Code: 1054, State: "42S22", Message: "Unknown column 'x' " + marker},
	}}})
	_, err := g.cli.Execute("SELECT x")
	require.Equal(t, uint16(1054), unwrapMy(t, err).Code)
	e := g.entries(t)
	require.Len(t, e, 1)
	if strings.Contains(e[0].Error, marker) {
		t.Fatal("the querylog holds the credential")
	}
	require.Equal(t, "1054 (42S22): Unknown column 'x' [redacted]", e[0].Error)
}

func TestQuitAndCancel(t *testing.T) {
	base := runtime.NumGoroutine()
	// settled waits until only extra goroutines besides base are left
	// (polled here: require.Eventually runs goroutines of its own)
	settled := func(extra int, why string) {
		for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > base+extra; time.Sleep(10 * time.Millisecond) {
			require.False(t, time.Now().After(deadline), "%s: goroutines %d, base %d", why, runtime.NumGoroutine(), base)
		}
	}
	g := serveGW(t, gwOpts{})
	require.NoError(t, g.cli.Quit())
	require.NoError(t, g.ended(t))
	settled(1, "COM_QUIT closes the database connection") // the fake database keeps its accept loop

	g2 := serveGW(t, gwOpts{})
	start := time.Now()
	g2.stop()
	require.NoError(t, g2.ended(t), "a cancel is not an error")
	require.Less(t, time.Since(start), time.Second)
	settled(2, "a cancel ends every session goroutine")
}

func TestPacketTooLarge(t *testing.T) {
	g := serveGW(t, gwOpts{})
	_, err := g.raw.Write([]byte{0xff, 0xff, 0xff, 0})
	require.NoError(t, err)
	require.Equal(t, &mysql.MyError{Code: 1153, State: "08S01", Message: "werbot: packet too large"}, errOf(t, g.reply(t)))
	require.ErrorIs(t, g.ended(t), errPacketTooLarge)
}

func TestLocalInfileNeverRelayed(t *testing.T) {
	g := serveGW(t, gwOpts{})
	_, err := g.cli.Execute("LOAD DATA LOCAL INFILE '/etc/passwd' INTO TABLE t")
	require.Equal(t, deniedErr("werbot: LOAD DATA LOCAL is not allowed"), unwrapMy(t, err),
		"the client reads the refusal, never the database's file request")
	require.ErrorIs(t, g.ended(t), errLocalInfile)
	e := g.rec.Entries()
	require.Len(t, e, 1)
	require.Equal(t, "werbot: LOAD DATA LOCAL is not allowed", e[0].Error)
}

// entryOf is the first querylog line of kind with text.
func entryOf(t *testing.T, es []dbproxy.Entry, kind, text string) dbproxy.Entry {
	t.Helper()
	i := slices.IndexFunc(es, func(e dbproxy.Entry) bool { return e.Kind == kind && e.Text == text })
	require.NotEqual(t, -1, i, "no %s line %q", kind, text)
	return es[i]
}
