package mysqlconnector

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// loggedCommands are commands of a client that have a line in the query log.
var loggedCommands = map[string]func(c *client.Conn) error{
	"query":   func(c *client.Conn) error { _, err := c.Execute("SELECT 2"); return err },
	"prepare": func(c *client.Conn) error { _, err := c.Prepare("SELECT 2"); return err },
	"init db": func(c *client.Conn) error { return c.UseDB("other") },
}

// dialTo is a dialer that leaves the connection to the database in conn.
func dialTo(conn *net.Conn) client.Dialer {
	return func(ctx context.Context, network, addr string) (_ net.Conn, err error) {
		*conn, err = tcpDial(ctx, network, addr)
		return *conn, err
	}
}

// TestDatabaseClosedIdle: a command that finds the connection closed by the
// database, with a goodbye (MySQL's ERR 4031) or without a word, never reaches
// it: the session ends and the query log has no line of the command. The client gets
// the goodbye as the answer, masked.
func TestDatabaseClosedIdle(t *testing.T) {
	plain := startDB(t, mysqltest.Options{Rows: 1})
	overTLS, ca := tlsDB(t)
	var goodbye bytes.Buffer
	w := bufio.NewWriter(&goodbye)
	require.NoError(t, writeErr(w, 0, 4031, "HY000", "disconnected xxx because of inactivity"))
	require.NoError(t, w.Flush())
	for name, c := range map[string]struct {
		db      *mysqltest.DB
		cfg     func(*mysqlv1.Config)
		hooks   gateway.SessionHooks
		goodbye []byte
		text    string // of the goodbye as the client gets it
	}{
		"silent":  {db: plain},
		"goodbye": {db: plain, goodbye: goodbye.Bytes(), text: "disconnected xxx because of inactivity"},
		"masked": {db: plain, hooks: gateway.SessionHooks{Mask: maskX}, goodbye: goodbye.Bytes(),
			text: "disconnected [masked] because of inactivity"},
		"tls": {db: overTLS, cfg: func(cfg *mysqlv1.Config) { cfg.TlsMode, cfg.CaPem = "verify-full", ca }},
	} {
		for command, do := range loggedCommands {
			t.Run(name+"/"+command, func(t *testing.T) {
				var conn net.Conn
				g := serveGW(t, gwOpts{on: c.db, cfg: c.cfg, hooks: c.hooks, dial: dialTo(&conn)})
				require.NoError(t, do(g.cli), "positive control")
				_, err := g.cli.Execute("SELECT 1") // the gateway's own reads after do are over
				require.NoError(t, err)
				sent := len(g.db.Queries())

				g.db.CloseConns(c.goodbye)
				require.Eventually(t, func() bool { return dbproxy.PeerClosed(conn) }, 5*time.Second, time.Millisecond)
				err = do(g.cli)
				require.Error(t, err)
				if c.goodbye != nil {
					var me *mysql.MyError
					require.ErrorAs(t, err, &me)
					require.Equal(t, mysql.MyError{Code: 4031, State: "HY000", Message: c.text}, *me)
				}
				require.ErrorIs(t, g.ended(t), errNotSent)
				require.Len(t, g.entries(t), 2)
				require.Len(t, g.db.Queries(), sent)
			})
		}
	}
}

// TestDatabaseStrayBytes: what waits on the connection and is no ERR, or no whole
// packet, is never the answer to a command that was not sent.
func TestDatabaseStrayBytes(t *testing.T) {
	for name, b := range map[string][]byte{
		"ok":   {7, 0, 0, 0, mysql.OK_HEADER, 0, 0, 2, 0, 0, 0},
		"half": {9, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var conn net.Conn
			g := serveGW(t, gwOpts{db: mysqltest.Options{Rows: 1}, dial: dialTo(&conn)})
			g.db.WriteOnly(b)
			require.Eventually(t, func() bool { return dbproxy.PeerClosed(conn) }, 5*time.Second, time.Millisecond)
			require.NoError(t, g.raw.SetDeadline(time.Now().Add(5*time.Second)))
			_, err := g.cli.Execute("SELECT 2")
			require.Error(t, err)
			require.ErrorIs(t, g.ended(t), errNotSent)
			require.Empty(t, g.entries(t))
		})
	}
}

// brokenConn is a connection to the database that breaks at the next write or read.
type brokenConn struct {
	net.Conn
	write, read atomic.Bool
}

func (c *brokenConn) Write(p []byte) (int, error) {
	if c.write.Load() {
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

func (c *brokenConn) Read(p []byte) (int, error) {
	if c.read.Load() {
		return 0, io.EOF
	}
	return c.Conn.Read(p)
}

// TestDatabaseLostAtCommand: a command that could not be sent has no line. One that
// was sent has a line with an error also without an answer: the database can have
// run it.
func TestDatabaseLostAtCommand(t *testing.T) {
	for name, c := range map[string]struct {
		lose  func(*brokenConn)
		lines int
		text  string // the error of the last line
	}{
		"before": {func(c *brokenConn) { c.write.Store(true) }, 1, ""},
		"after":  {func(c *brokenConn) { c.read.Store(true) }, 2, "mysql: no valid answer from the database"},
	} {
		t.Run(name, func(t *testing.T) {
			var conn *brokenConn
			g := serveGW(t, gwOpts{db: mysqltest.Options{Rows: 1}, dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				nc, err := tcpDial(ctx, network, addr)
				conn = &brokenConn{Conn: nc}
				return conn, err
			}})
			_, err := g.cli.Execute("SELECT 1")
			require.NoError(t, err)
			c.lose(conn)
			_, err = g.cli.Execute("SELECT 2")
			require.Error(t, err)
			require.Error(t, g.ended(t))
			es := g.entries(t)
			require.Len(t, es, c.lines)
			require.Equal(t, c.text, es[len(es)-1].Error)
		})
	}
}
