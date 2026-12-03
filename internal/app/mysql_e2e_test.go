package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// A mysql session through the pool gateway over an SSH direct-tcpip
// channel, against an in-process fake database: the client logs in without
// a password, the gateway with the resource's. A query rule denies DROP
// TABLE before the database sees it; the denial is audited with its classes
// and reasons, both operations are lines of the verified querylog, and the
// session start carries no database (Ruling C19).
func TestMySQLThroughPipeline(t *testing.T) {
	s, hc := startStackEnv(t, nil)
	const secret = "werbot-mysql-e2e-secret-41d9" //nolint:gosec // the test resource password; it must not leak
	db := mysqltest.Start(t, mysqltest.Options{User: "app", Password: secret})
	host, port := hostPort(t, db.Addr)
	cfg := &mysqlv1.Config{Host: host, Port: port, Database: "app", Username: "app", TlsMode: "disable"}
	res := s.createResource(t, s.gatewayID, "my", "mysql", cfg, secret, true)
	s.commandRule(t, res, "deny", denySQLMessage, "destructive")
	s.resourceReady(t, "my")

	target := "my:" + strconv.Itoa(int(port))
	require.Eventually(t, func() bool { // the rule reaches the gateway with a snapshot
		conn := s.mysqlConnect(t, target)
		defer conn.Close() //nolint:errcheck // probe
		_, err := conn.Execute("DROP TABLE no_such_table")
		me, ok := errors.AsType[*mysql.MyError](err)
		return ok && me.Code == mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR && me.Message == "werbot: query denied: "+denySQLMessage
	}, settle, 200*time.Millisecond)

	conn := s.mysqlConnect(t, target)
	_, err := conn.Execute("DROP TABLE t")
	me, ok := errors.AsType[*mysql.MyError](err)
	require.True(t, ok, err)
	assert.Equal(t, uint16(mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR), me.Code)
	_, err = conn.Execute("SELECT 1")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	assert.NotContains(t, db.Queries(), "DROP TABLE t", "the denied text never reached the database")

	ctx := context.Background()
	sid := lastEndedSession(t, s, res)
	lines := s.querylog(t, hc, sid, secret)
	decisions := map[string]string{}
	for _, l := range lines {
		assert.Equal(t, "query", l.Kind)
		decisions[l.SQL] = l.Decision
	}
	assert.Equal(t, map[string]string{"DROP TABLE t": "deny", "SELECT 1": "allow"}, decisions)
	var queries int64
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT queries FROM session WHERE id = $1", sid).Scan(&queries))
	assert.EqualValues(t, 2, queries, "session.queries counts the querylog lines")

	var raw []byte
	require.EventuallyWithT(t, func(c *assert.CollectT) { // a person's denial reaches the server with a heartbeat
		require.NoError(c, s.pool.QueryRow(ctx, `SELECT data FROM audit_event WHERE action = 'session.command_denied'
			AND target_id = $1`, sid.String()).Scan(&raw))
	}, 20*time.Second, 200*time.Millisecond)
	var denial struct{ Classes, Reasons []string }
	require.NoError(t, json.Unmarshal(raw, &denial))
	assert.Equal(t, []string{"destructive"}, denial.Classes)
	assert.NotEmpty(t, denial.Reasons)
	var hasDB bool
	require.NoError(t, s.pool.QueryRow(ctx, `SELECT data ? 'db_name' FROM audit_event
		WHERE action = 'session.start' AND data->>'session_id' = $1`, sid.String()).Scan(&hasDB))
	assert.False(t, hasDB, "no PreSession: session.start has no db_name (Ruling C19)")
	var leaked int
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT count(*) FROM audit_event WHERE strpos(data::text, $1) > 0", secret).Scan(&leaked))
	if leaked != 0 {
		t.Fatal("the resource password reached the audit log")
	}
}

// mysqlConnect logs alice in to target (<resource>:<port>) through the
// gateway over a direct-tcpip channel of an SSH connection of its own.
func (s *stack) mysqlConnect(t *testing.T, target string) *client.Conn {
	t.Helper()
	resource, _, err := net.SplitHostPort(target)
	require.NoError(t, err)
	c, _, err := s.dial(s.gwSSH, "alice+"+resource, s.key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	conn, err := client.ConnectWithDialer(context.Background(), "tcp", target, "alice", "", "",
		func(context.Context, string, string) (net.Conn, error) { return c.Dial("tcp", target) })
	require.NoError(t, err)
	return conn
}

// lastEndedSession waits up to 20s for the latest session of resource to
// end and returns it.
func lastEndedSession(t *testing.T, s *stack, resource uuid.UUID) uuid.UUID {
	t.Helper()
	var sid uuid.UUID
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var ended bool
		require.NoError(c, s.pool.QueryRow(context.Background(), `SELECT id, ended_at IS NOT NULL FROM session
			WHERE resource_id = $1 ORDER BY started_at DESC LIMIT 1`, resource).Scan(&sid, &ended))
		assert.True(c, ended)
	}, 20*time.Second, 100*time.Millisecond)
	return sid
}
