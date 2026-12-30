package app

import (
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// standSecret is the password of the accounts of deploy/e2e/databases.
const standSecret = "werbot-stand-pw" //nolint:gosec // the stand's fixed password

// standAddr is the database server that env names (make e2e-databases);
// without it the test skips.
func standAddr(t *testing.T, env string) (string, uint32) {
	t.Helper()
	addr := os.Getenv(env)
	if addr == "" {
		t.Skip(env + " is not set (make e2e-databases)")
	}
	return hostPort(t, addr)
}

// standResource is a resource of the stand's server, ready behind a gateway.
func standResource(t *testing.T, name, typ string, port uint32, cfg proto.Message) (s *stack, target string, lastLine func() querylogLine) {
	t.Helper()
	s, hc := startStackEnv(t, nil)
	res := s.createResource(t, s.gatewayID, name, typ, cfg, standSecret, true)
	s.resourceReady(t, name)
	return s, name + ":" + strconv.Itoa(int(port)), func() querylogLine {
		lines := s.querylog(t, hc, lastEndedSession(t, s, res), standSecret)
		require.NotEmpty(t, lines)
		return lines[len(lines)-1]
	}
}

// A client that closes its SSH channel while a statement runs does not get
// the reply; the gateway does, and the line says how the statement ended.
func TestMySQLReplyAfterTheClientLeft(t *testing.T) {
	host, port := standAddr(t, "WERBOT_TEST_MYSQL")
	ca, err := os.ReadFile("../../deploy/e2e/databases/tls/ca.pem")
	require.NoError(t, err, "make e2e-databases runs gencerts.sh")
	s, target, lastLine := standResource(t, "my", "mysql", port, &mysqlv1.Config{Host: host, Port: port,
		Database: "app", Username: "werbot", TlsMode: "verify-full", CaPem: string(ca)})
	conn := s.mysqlConnect(t, target)
	go func() { _, _ = conn.Execute("SELECT SLEEP(1)") }()
	leaveAfterHalfASecond(conn.Conn.Conn)
	l := lastLine()
	assert.Equal(t, [3]string{"SELECT SLEEP(1)", "allow", ""}, [3]string{l.SQL, l.Decision, l.Error})
	assert.Positive(t, l.Bytes)
}

func TestMongoReplyAfterTheClientLeft(t *testing.T) {
	host, port := standAddr(t, "WERBOT_TEST_MONGO")
	s, target, lastLine := standResource(t, "mg", "mongodb", port, &mongodbv1.Config{Host: host, Port: port,
		ReplicaSet: "rs0", TlsMode: "disable", AuthDb: "admin", Username: "app"})
	nc, db := s.connect(t, target), "e2e"+strconv.FormatInt(time.Now().UnixNano(), 36)
	_, err := mongotest.Command(nc, 1, bson.D{{Key: "insert", Value: "t"}, {Key: "documents", Value: bson.A{bson.D{{Key: "i", Value: 1}}}}, {Key: "$db", Value: db}})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = mongotest.Command(s.connect(t, target), 1, bson.D{{Key: "dropDatabase", Value: 1}, {Key: "$db", Value: db}})
	})
	require.NoError(t, mongotest.Send(nc, 2, 0, bson.D{{Key: "find", Value: "t"}, {Key: "filter", Value: bson.D{{Key: "$where", Value: "sleep(1000) || true"}}}, {Key: "$db", Value: db}}))
	leaveAfterHalfASecond(nc)
	l := lastLine()
	assert.Contains(t, l.Command, "$where")
	assert.Equal(t, [2]string{"allow", ""}, [2]string{l.Decision, l.Error})
	assert.Positive(t, l.Bytes)
}

// leaveAfterHalfASecond closes nc while its statement runs.
func leaveAfterHalfASecond(nc net.Conn) {
	time.Sleep(500 * time.Millisecond)
	_ = nc.Close()
}
