package mongoconnector

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

func TestConnectorRegistered(t *testing.T) {
	c, ok := gateway.LookupConnector("mongodb")
	require.True(t, ok)
	require.Equal(t, "mongodb", c.Type())
	require.Equal(t, []gateway.Kind{gateway.KindStream}, c.Kinds())
	require.EqualError(t, c.Serve(t.Context(), &gateway.Session{}), "mongodb: remote forwards are not supported")
}

func TestDialsTarget(t *testing.T) {
	_, ok := any(Connector{}).(gateway.TargetDialer)
	require.True(t, ok, "the database is dialled through Session.Dial (Ruling C11)")
}

// recorder records the networks and addresses a dial asks for.
type recorder struct {
	mu          sync.Mutex
	nets, addrs []string
	fail        bool
}

func (r *recorder) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	r.mu.Lock()
	r.nets, r.addrs = append(r.nets, network), append(r.addrs, addr)
	r.mu.Unlock()
	if r.fail {
		return nil, errors.New("recorded, not dialed")
	}
	return tcpDial(ctx, network, addr)
}

func TestDialUsesSessionDialer(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	r := &recorder{}
	up, err := dialUpstream(t.Context(), r.dial, configOf(t, db), "app", passwordSecret(marker))
	require.NoError(t, err)
	up.close()
	require.Equal(t, []string{"tcp"}, r.nets)
	require.Equal(t, []string{db.Addr}, r.addrs)

	r = &recorder{fail: true} // a host that looks like a socket path still dials tcp
	for host, want := range map[string]string{"db.invalid": "db.invalid:27017", "::1": "[::1]:27017", "/tmp/mongodb.sock": "/tmp/mongodb.sock:27017"} {
		r.nets, r.addrs = nil, nil
		_, err := dialUpstream(t.Context(), r.dial, &mongodbv1.Config{Host: host, Port: 27017, TlsMode: "disable"}, "app", passwordSecret(marker))
		require.Error(t, err)
		require.Equal(t, []string{"tcp"}, r.nets, host)
		require.Equal(t, []string{want}, r.addrs)
	}
}

// secondaryOf is the hello of a secondary of rs0 whose primary is primary
// and whose hosts are hosts.
func secondaryOf(primary string, hosts ...string) bson.D {
	return bson.D{{Key: "isWritablePrimary", Value: false}, {Key: "secondary", Value: true}, {Key: "setName", Value: "rs0"},
		{Key: "hosts", Value: hosts}, {Key: "primary", Value: primary}}
}

func TestMongoPrimaryRedirectOnlyWithinHosts(t *testing.T) {
	primary := startDB(t, mongotest.Options{Hello: bson.D{{Key: "setName", Value: "rs0"}}})
	rs0 := func(c *mongodbv1.Config) { c.ReplicaSet = "rs0" }

	seed := startDB(t, mongotest.Options{Hello: secondaryOf(primary.Addr, "seed:1", primary.Addr)})
	r := &recorder{}
	g := listenGW(t, gwOpts{db: seed, cfg: rs0, dial: r.dial})
	okReply(t, run(t, g.conn(t), 1, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}}))
	require.Equal(t, []string{"ping"}, primary.Commands(), "the session runs on the primary of the seed's hosts")
	require.Empty(t, seed.Commands())
	require.Equal(t, []string{seed.Addr, primary.Addr}, r.addrs, "one redirect, through the session's dialer")
	require.Empty(t, seed.Logins(), "no login on the secondary")

	for name, c := range map[string]struct {
		hello bson.D
		cfg   func(*mongodbv1.Config)
		err   string
	}{
		"primary outside hosts": {secondaryOf("evil:1", "seed:1", primary.Addr), rs0, "no primary"},
		"no primary":            {secondaryOf("", "seed:1"), rs0, "no primary"},
		"set name":              {bson.D{{Key: "setName", Value: "x"}}, rs0, "replica set name mismatch"},
		"redirect to secondary": {secondaryOf(seed2(t).Addr, "seed:1", seed2(t).Addr), rs0, "no primary"},
	} {
		t.Run(name, func(t *testing.T) {
			db := startDB(t, mongotest.Options{Hello: c.hello})
			g := listenGW(t, gwOpts{db: db, cfg: c.cfg})
			require.EqualError(t, g.failed(t), "mongodb: connection failed: "+c.err)
		})
	}
}

// seed2 is a secondary that names itself as primary: a redirect to it
// must find a writable primary there.
func seed2(t *testing.T) *mongotest.DB {
	t.Helper()
	return startDB(t, mongotest.Options{Hello: secondaryOf("", "seed:1")})
}

func TestMongoRedirectNeedsReplicaSet(t *testing.T) {
	primary := startDB(t, mongotest.Options{})
	seed := startDB(t, mongotest.Options{Hello: secondaryOf(primary.Addr, primary.Addr)})
	g := listenGW(t, gwOpts{db: seed})
	require.EqualError(t, g.failed(t), "mongodb: connection failed: no primary", "without replica_set a secondary seed is refused")
	require.Zero(t, primary.Conns())

	mongos := startDB(t, mongotest.Options{Hello: bson.D{{Key: "isWritablePrimary", Value: false}, {Key: "msg", Value: "isdbgrid"}}})
	g = listenGW(t, gwOpts{db: mongos})
	okReply(t, run(t, g.conn(t), 1, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}}))
	require.Equal(t, []string{"ping"}, mongos.Commands(), "a mongos is one host")
}

// failed is the Serve error of a session whose login failed: the client's
// hello gets HostUnreachable.
func (g *gw) failed(t *testing.T) error {
	t.Helper()
	r := run(t, g.conn(t), 1, bson.D{{Key: "hello", Value: 1}, {Key: "$db", Value: "admin"}})
	require.Equal(t, "werbot: connection to docs failed", errmsg(t, r, 6))
	require.Equal(t, "HostUnreachable", stringOf(r, "codeName"))
	return g.serveErr(t)
}

func TestMongoUpstreamFailure(t *testing.T) {
	db := startDB(t, mongotest.Options{Users: map[string]string{"app": "another-password"}})
	g := listenGW(t, gwOpts{db: db})
	err := g.failed(t)
	require.ErrorContains(t, err, "mongodb: connection failed: authentication failed")
	if strings.Contains(err.Error(), marker) {
		t.Fatal("the Serve error carries the password")
	}

	g = listenGW(t, gwOpts{db: db})
	r := opQuery(t, g.conn(t), 6, bson.D{{Key: "isMaster", Value: 1}})
	require.Equal(t, "werbot: connection to docs failed", errmsg(t, r, 6), "an OP_QUERY handshake gets the error in an OP_REPLY")
	require.Error(t, g.serveErr(t))
	require.Empty(t, db.Logins())
}

func TestMongoSessionNeedsUsername(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	for name, c := range map[string]struct {
		hooks gateway.SessionHooks
		cfg   func(*mongodbv1.Config)
		err   string
	}{
		"agent":  {gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxResultBytes: 1 << 20}}, func(c *mongodbv1.Config) { c.AgentUsername = "" }, "mongodb: agent_username is not set"},
		"person": {gateway.SessionHooks{}, func(c *mongodbv1.Config) { c.Username = "" }, "mongodb: username is not set"},
	} {
		t.Run(name, func(t *testing.T) {
			g := listenGW(t, gwOpts{db: db, cfg: c.cfg, hooks: c.hooks})
			require.EqualError(t, g.failed(t), c.err)
		})
	}
	require.Zero(t, db.Conns(), "refused before dialling (Ruling G20)")

	g := listenGW(t, gwOpts{db: startDB(t, mongotest.Options{Users: map[string]string{}}), cfg: func(c *mongodbv1.Config) { c.Username = "" },
		secret: &gateway.Secret{Kind: "password"}})
	okReply(t, run(t, g.conn(t), 1, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "admin"}}))
}
