package app

import (
	"context"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// A mongodb session through the pool gateway over an SSH direct-tcpip
// channel, against an in-process fake database: the client sends no
// credential, the gateway logs in with the resource's (SCRAM-SHA-256). A
// query rule denies drop before the database sees it; both commands are
// command lines of the verified querylog, and the password reaches neither
// it nor the audit log.
func TestMongoThroughPipeline(t *testing.T) {
	s, hc := startStackEnv(t, nil)
	const secret = "werbot-mongo-e2e-secret-7e21" //nolint:gosec // the test resource password; it must not leak
	db := mongotest.Start(t, mongotest.Options{Users: map[string]string{"app": secret}})
	host, port := hostPort(t, db.Addr)
	cfg := &mongodbv1.Config{Host: host, Port: port, Username: "app", TlsMode: "disable"}
	res := s.createResource(t, s.gatewayID, "mg", "mongodb", cfg, secret, true)
	s.commandRule(t, res, "deny", denySQLMessage, "destructive")
	s.resourceReady(t, "mg")

	target := "mg:" + strconv.Itoa(int(port))
	drop := bson.D{{Key: "drop", Value: "t"}, {Key: "$db", Value: "app"}}
	require.Eventually(t, func() bool { // the rule reaches the gateway with a snapshot
		r, err := mongotest.Command(s.mongoConnect(t, target), 1, drop)
		msg, _ := r.Lookup("errmsg").StringValueOK()
		return err == nil && msg == "werbot: query denied: "+denySQLMessage
	}, settle, 200*time.Millisecond)

	nc := s.mongoConnect(t, target)
	r, err := mongotest.Command(nc, 1, drop)
	require.NoError(t, err)
	code, _ := r.Lookup("code").AsInt64OK()
	assert.Equal(t, int64(13), code)
	r, err = mongotest.Command(nc, 2, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}})
	require.NoError(t, err)
	ok, _ := r.Lookup("ok").AsFloat64OK()
	assert.Equal(t, 1.0, ok)
	require.NoError(t, nc.Close())
	assert.False(t, slices.Contains(db.Commands(), "drop"), "the denied command never reached the database")
	assert.Contains(t, db.Logins(), "app")

	ctx := context.Background()
	sid := lastEndedSession(t, s, res)
	lines := s.querylog(t, hc, sid, secret)
	var decisions []string
	for _, l := range lines {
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

// mongoConnect opens target (<resource>:<port>) through the gateway over a
// direct-tcpip channel of an SSH connection of alice's own.
func (s *stack) mongoConnect(t *testing.T, target string) net.Conn {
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
