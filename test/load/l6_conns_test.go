//go:build load

package load

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// dialer opens the byte stream of one database session.
type dialer func(ctx context.Context) (net.Conn, error)

// direct dials addr on the stand's public network (Linux: the host reaches it).
func direct(addr string) dialer {
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

// through opens a direct-tcpip channel of c to target, as werbot connect
// does: a new session on the gateway c is connected to.
func through(c *gossh.Client, target string) dialer {
	return func(ctx context.Context) (net.Conn, error) { return c.DialContext(ctx, "tcp", target) }
}

// gw1SSH is gw1's SSH entry on the stand's public network
// (test/cluster/docker-compose.yaml). The latency and connect rows dial it
// straight, without nginx: the nginx hop is covered by the cluster
// scenarios (owner decision 2026-12-02).
const gw1SSH = "10.231.0.21:2222"

// dialGW1 connects to gw1's SSH entry as user with alice's key, pinned to
// the pool host key. The gateway takes the PROXY protocol on its entry, so
// the connection starts with the header nginx would send, naming this
// host. Cleanup closes the client.
func dialGW1(t *testing.T, user string) *gossh.Client {
	t.Helper()
	c, err := net.DialTimeout("tcp", gw1SSH, 10*time.Second)
	require.NoError(t, err, "dial gw1")
	_, err = c.Write([]byte(proxyLine(c.LocalAddr(), c.RemoteAddr())))
	require.NoError(t, err, "PROXY header to gw1")
	cfg := &gossh.ClientConfig{User: user, Auth: []gossh.AuthMethod{gossh.PublicKeys(st.Key)},
		HostKeyCallback: gossh.FixedHostKey(st.HostKey), Timeout: 10 * time.Second}
	cc, chans, reqs, err := gossh.NewClientConn(c, gw1SSH, cfg)
	require.NoError(t, err, "SSH to gw1 as %s", user)
	client := gossh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// proxyLine is the PROXY protocol v1 header of a TCP4 connection from l to r.
func proxyLine(l, r net.Addr) string {
	la, ra := l.(*net.TCPAddr), r.(*net.TCPAddr)
	return fmt.Sprintf("PROXY TCP4 %s %s %d %d\r\n", la.IP, ra.IP, la.Port, ra.Port)
}

// l6Conn is one database session: its operations, nil where the protocol
// has no such row.
type l6Conn struct {
	repeated, prepared, newText, stream func(context.Context) error
	close                               func()
}

// l6DB is a database target of the phase-3 stand: the resource, its direct
// address and how to open a session (user and password: the target's
// primary account directly; user and no password through the gateway,
// which logs in itself).
type l6DB struct {
	resource, port, ip string
	user               string // the user name sent through the gateway
	open               func(ctx context.Context, dial dialer, user, pass string) (*l6Conn, error)
	connect            func(ctx context.Context, dial dialer, user, pass string) error
	seed               func(ctx context.Context, dial dialer, user, pass string) error // stores the stream value directly; nil: none
	streamBytes        float64                                                         // payload bytes of the stream operation
	// tcpHost, when set, holds the stream row to a "tcp" resource of the
	// pool to this host (the database resource's host) in the same run, not
	// to direct (tcpRef; owner decisions 2026-12-02, after O7 and preflight
	// 26: Ruling L6-a). Redis: no relay without Werbot's SSH transport
	// carries what it does. MySQL: the database is the bound and runs slower
	// beside the transport's load on the shared stand host, in both rows.
	tcpHost string
}

// texts numbers the new texts of this process: each is sent once.
var texts atomic.Int64

func newText() string { return "SELECT " + strconv.FormatInt(texts.Add(1), 10) }

// The streams: 100 000 rows of 1 KiB (PostgreSQL; MySQL from five crossed
// tables of ten rows) and a Redis value of 64 MiB.
const (
	pgStream       = "SELECT repeat('x', 1024) FROM generate_series(1, 100000)"
	mysqlStream    = "WITH d(n) AS (SELECT 0 UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9) SELECT REPEAT('x', 1024) FROM d a, d b, d c, d e, d f"
	redisStream    = 64 << 20
	redisStreamKey = "l6:stream"
)

var l6DBs = []l6DB{
	{"prod-db", "5432", "10.231.0.51", "alice", openPG, connectPG, nil, 100_000 * 1024, ""},
	{"prod-mysql", "3306", "10.231.0.52", "alice", openMySQL, connectMySQL, nil, 100_000 * 1024, "mysqltarget"},
	{"prod-redis", "6379", "10.231.0.53", "", openRedis, connectRedis, seedRedisStream, redisStream, "redistarget"}, // no AUTH, as a client of werbot connect
}

func dialPG(ctx context.Context, dial dialer, user, pass string) (*pgconn.PgConn, error) {
	cfg, err := pgconn.ParseConfig("postgres://" + user + "@target/app?sslmode=disable")
	if err != nil {
		return nil, err
	}
	cfg.Password = pass
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }
	return pgconn.ConnectConfig(ctx, cfg)
}

func connectPG(ctx context.Context, dial dialer, user, pass string) error {
	c, err := dialPG(ctx, dial, user, pass)
	if err == nil {
		err = c.Close(ctx)
	}
	return err
}

func openPG(ctx context.Context, dial dialer, user, pass string) (*l6Conn, error) {
	c, err := dialPG(ctx, dial, user, pass)
	if err != nil {
		return nil, err
	}
	if _, err := c.Prepare(ctx, "l6", "SELECT $1::int", nil); err != nil {
		_ = c.Close(ctx)
		return nil, err
	}
	run := func(text func() string) func(context.Context) error {
		return func(ctx context.Context) error { _, err := c.Exec(ctx, text()).ReadAll(); return err }
	}
	return &l6Conn{
		repeated: run(func() string { return "SELECT 1" }),
		prepared: func(ctx context.Context) error {
			_, err := c.ExecPrepared(ctx, "l6", [][]byte{[]byte("42")}, nil, nil).Close()
			return err
		},
		newText: run(newText),
		stream: func(ctx context.Context) error {
			rr := c.ExecParams(ctx, pgStream, nil, nil, nil, nil)
			for rr.NextRow() {
			}
			_, err := rr.Close()
			return err
		},
		close: func() { _ = c.Close(context.Background()) },
	}, nil
}

func mysqlConnector(dial dialer, user, pass string) (driver.Connector, error) {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = user, pass, "tcp", "target:3306", "app"
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }
	return mysql.NewConnector(cfg)
}

func connectMySQL(ctx context.Context, dial dialer, user, pass string) error {
	cn, err := mysqlConnector(dial, user, pass)
	if err != nil {
		return err
	}
	c, err := cn.Connect(ctx)
	if err == nil {
		err = c.Close()
	}
	return err
}

func openMySQL(ctx context.Context, dial dialer, user, pass string) (*l6Conn, error) {
	cn, err := mysqlConnector(dial, user, pass)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(cn)
	db.SetMaxOpenConns(1) // one session
	stmt, err := db.PrepareContext(ctx, "SELECT ?")
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	run := func(text func() string, args ...any) func(context.Context) error {
		return func(ctx context.Context) error { var n int64; return db.QueryRowContext(ctx, text(), args...).Scan(&n) }
	}
	return &l6Conn{
		repeated: run(func() string { return "SELECT 1" }),
		prepared: func(ctx context.Context) error { var n int64; return stmt.QueryRowContext(ctx, 42).Scan(&n) },
		newText:  run(newText),
		stream: func(ctx context.Context) error {
			rows, err := db.QueryContext(ctx, mysqlStream)
			if err != nil {
				return err
			}
			defer rows.Close()
			var b sql.RawBytes
			for rows.Next() {
				if err := rows.Scan(&b); err != nil {
					return err
				}
			}
			return rows.Err()
		},
		close: func() { _ = stmt.Close(); _ = db.Close() },
	}, nil
}

// redisClient is a client of one connection without retries (a failure is
// never hidden) and without socket deadlines (-2): an SSH channel refuses
// them, and the direct client skips them too, so both sides do the same work.
func redisClient(dial dialer, user, pass string) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: "target:6379", Username: user, Password: pass, Protocol: 2, DisableIdentity: true,
		PoolSize: 1, MaxRetries: -1, ReadTimeout: -2, WriteTimeout: -2,
		Dialer: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }})
}

func connectRedis(ctx context.Context, dial dialer, user, pass string) error {
	rdb := redisClient(dial, user, pass)
	defer func() { _ = rdb.Close() }()
	return rdb.Ping(ctx).Err()
}

func openRedis(ctx context.Context, dial dialer, user, pass string) (*l6Conn, error) {
	rdb := redisClient(dial, user, pass)
	conn := rdb.Conn()
	if err := conn.Ping(ctx).Err(); err != nil {
		_ = conn.Close()
		_ = rdb.Close()
		return nil, err
	}
	return &l6Conn{
		repeated: func(ctx context.Context) error { return conn.Get(ctx, "order:1").Err() },
		stream:   func(ctx context.Context) error { return conn.Get(ctx, redisStreamKey).Err() },
		close:    func() { _ = conn.Close(); _ = rdb.Close() },
	}, nil
}

// seedRedisStream stores the Redis stream value directly as the primary account.
func seedRedisStream(ctx context.Context, dial dialer, user, pass string) error {
	rdb := redisClient(dial, user, pass)
	defer func() { _ = rdb.Close() }()
	return rdb.Set(ctx, redisStreamKey, strings.Repeat("s", redisStream), 0).Err()
}
