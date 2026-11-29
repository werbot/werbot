package app

import (
	"bufio"
	"context"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/redcon"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	"github.com/werbot/werbot/internal/connector/redis"
)

// A redis session through the pool gateway over an SSH direct-tcpip
// channel, against an in-process fake database (redcon): the client sends
// no credential, the gateway logs in with the resource's. A query rule
// denies FLUSHALL before the database sees it; both commands are command
// lines of the verified querylog, and the password reaches neither it nor
// the audit log.
func TestRedisThroughPipeline(t *testing.T) {
	s, hc := startStackEnv(t, nil)
	const secret = "werbot-redis-e2e-secret-5c3a" //nolint:gosec // the test resource password; it must not leak
	db := startRedisFake(t, secret)
	host, port := hostPort(t, db.addr)
	cfg := &redisv1.Config{Host: host, Port: port, Username: "app", TlsMode: "disable"}
	res := s.createResource(t, s.gatewayID, "rd", "redis", cfg, secret, true)
	s.commandRule(t, res, "deny", denySQLMessage, "destructive")
	s.resourceReady(t, "rd")

	target := "rd:" + strconv.Itoa(int(port))
	denied := "-ERR werbot: query denied: " + denySQLMessage + "\r\n"
	require.Eventually(t, func() bool { // the rule reaches the gateway with a snapshot
		nc := s.redisConnect(t, target)
		return redisDo(t, nc, bufio.NewReader(nc), "FLUSHALL") == denied
	}, settle, 200*time.Millisecond)

	nc := s.redisConnect(t, target)
	r := bufio.NewReader(nc)
	assert.Equal(t, denied, redisDo(t, nc, r, "FLUSHALL"))
	assert.Equal(t, "+PONG\r\n", redisDo(t, nc, r, "PING"))
	require.NoError(t, nc.Close())
	assert.NotContains(t, db.commands(), "FLUSHALL", "the denied command never reached the database")
	assert.Contains(t, db.commands(), "AUTH [masked] [masked]", "the gateway logged in as a user with the resource's password (the fake accepts only app)")

	ctx := context.Background()
	sid := lastEndedSession(t, s, res)
	var decisions []string
	for _, l := range s.querylog(t, hc, sid, secret) {
		assert.Equal(t, "command", l.Kind)
		decisions = append(decisions, l.Decision)
	}
	assert.Equal(t, []string{"deny", "allow"}, decisions)
	var leaked int
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT count(*) FROM audit_event WHERE strpos(data::text, $1) > 0", secret).Scan(&leaked))
	if leaked != 0 {
		t.Fatal("the resource password reached the audit log")
	}
}

// redisFake is a Redis fake that knows AUTH app <password>, PING and
// FLUSHALL, and keeps every command it got (masked: no password in a test
// message).
type redisFake struct {
	addr string
	mu   sync.Mutex
	cmds []string
}

func startRedisFake(t *testing.T, password string) *redisFake {
	t.Helper()
	f := &redisFake{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f.addr = ln.Addr().String()
	srv := redcon.NewServer("", func(conn redcon.Conn, cmd redcon.Command) {
		f.mu.Lock()
		f.cmds = append(f.cmds, redis.FormatArgs(redis.MaskArgs(cmd.Args)))
		f.mu.Unlock()
		switch strings.ToUpper(string(cmd.Args[0])) {
		case "AUTH":
			if len(cmd.Args) == 3 && string(cmd.Args[1]) == "app" && string(cmd.Args[2]) == password {
				conn.WriteString("OK")
			} else {
				conn.WriteError("WRONGPASS invalid username-password pair or user is disabled.")
			}
		case "PING":
			conn.WriteString("PONG")
		case "FLUSHALL":
			conn.WriteString("OK")
		default:
			conn.WriteError("ERR unknown command")
		}
	}, nil, nil)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

func (f *redisFake) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cmds)
}

// redisConnect opens target (<resource>:<port>) through the gateway over a
// direct-tcpip channel of an SSH connection of alice's own.
func (s *stack) redisConnect(t *testing.T, target string) net.Conn {
	t.Helper()
	resource, _, err := net.SplitHostPort(target)
	require.NoError(t, err)
	c, _, err := s.dial(s.gwSSH, "alice+"+resource, s.key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	nc, err := c.Dial("tcp", target)
	require.NoError(t, err)
	t.Cleanup(func() { _ = nc.Close() })
	return nc
}

// redisDo sends the command args on nc and reads its one-line reply.
func redisDo(t *testing.T, nc net.Conn, r *bufio.Reader, args ...string) string {
	t.Helper()
	b := redcon.AppendArray(nil, len(args))
	for _, a := range args {
		b = redcon.AppendBulkString(b, a)
	}
	_, err := nc.Write(b)
	require.NoError(t, err)
	line, err := r.ReadString('\n')
	require.NoError(t, err)
	return line
}
