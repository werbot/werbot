package db_test

import (
	"context"
	"net"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// lostHostMax is after how many seconds a connection to a lost host has to end.
const lostHostMax = 30

// silentHost takes connections and never says a word.
func silentHost(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

// Open asks the next host of the URL when the first one has said nothing for connect_timeout.
func TestOpenAsksNextHost(t *testing.T) {
	base, _ := dbtest.New(t)
	u, err := url.Parse(base.Config().ConnString())
	require.NoError(t, err)
	u.Host = silentHost(t) + "," + u.Host
	start := time.Now()
	pool, err := db.Open(t.Context(), withParams(t, u.String(), map[string]string{"connect_timeout": "1", "target_session_attrs": "read-write"}))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	assert.InDelta(t, 1.5, time.Since(start).Seconds(), 1, "connect_timeout of the first host")
}

// The configuration of the pool, which LISTEN copies, opens sockets that end when the host
// is lost, whether they are quiet or wait for an answer.
func TestOpenLimitsLostHost(t *testing.T) {
	_, dbURL := dbtest.New(t)
	pool, err := db.Open(t.Context(), dbURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	conn, err := pool.Config().ConnConfig.DialFunc(t.Context(), "tcp", silentHost(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	raw, err := conn.(*net.TCPConn).SyscallConn()
	require.NoError(t, err)
	opt := func(name int) (v int) {
		var err error
		require.NoError(t, raw.Control(func(fd uintptr) { v, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, name) }))
		require.NoError(t, err)
		return v
	}
	quiet := opt(unix.TCP_KEEPIDLE) + opt(unix.TCP_KEEPINTVL)*opt(unix.TCP_KEEPCNT)
	assert.Positive(t, quiet)
	assert.LessOrEqual(t, quiet, lostHostMax, "a quiet connection")
	unconfirmed := opt(unix.TCP_USER_TIMEOUT)
	assert.Positive(t, unconfirmed)
	assert.LessOrEqual(t, unconfirmed, lostHostMax*1000, "a connection with unconfirmed data")
}

// A URL with the directory of a unix socket has no TCP connection to set anything on.
func TestOpenUnixSocket(t *testing.T) {
	_, dbURL := dbtest.New(t)
	pool, err := db.Open(t.Context(), dbURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), ".s.PGSQL.5432"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	conn, err := pool.Config().ConnConfig.DialFunc(t.Context(), "unix", ln.Addr().String())
	require.NoError(t, err)
	assert.NoError(t, conn.Close())
}

// A connection that only waits outlives that limit while the host is there.
func TestQuietConnectionStays(t *testing.T) {
	t.Parallel()
	_, dbURL := dbtest.New(t)
	pool, err := db.Open(t.Context(), dbURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	conn, err := pgx.ConnectConfig(t.Context(), pool.Config().ConnConfig.Copy())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	_, err = conn.Exec(t.Context(), "LISTEN quiet")
	require.NoError(t, err)
	time.AfterFunc((lostHostMax+5)*time.Second, func() { _, _ = pool.Exec(context.Background(), "NOTIFY quiet") })
	ctx, cancel := context.WithTimeout(t.Context(), 2*lostHostMax*time.Second)
	defer cancel()
	_, err = conn.WaitForNotification(ctx)
	assert.NoError(t, err)
}
