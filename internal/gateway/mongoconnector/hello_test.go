package mongoconnector

import (
	"encoding/binary"
	"io"
	"net"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// topology is a hello of a replica set member with everything the client
// must never see.
var topology = bson.D{{Key: "hosts", Value: bson.A{"db1.internal:27017", "db2.internal:27017"}},
	{Key: "setName", Value: "rs0"}, {Key: "primary", Value: "db1.internal:27017"}, {Key: "me", Value: "db1.internal:27017"},
	{Key: "compression", Value: bson.A{"zlib"}}, {Key: "saslSupportedMechs", Value: bson.A{"SCRAM-SHA-256"}},
	{Key: "topologyVersion", Value: bson.D{{Key: "counter", Value: int64(1)}}}, {Key: "msg", Value: "x"},
	{Key: "speculativeAuthenticate", Value: bson.D{{Key: "done", Value: true}}}, {Key: "maxWireVersion", Value: int32(21)}}

// helloKeys are the keys of the gateway's hello reply, in order.
var helloKeys = []string{"isWritablePrimary", "helloOk", "maxBsonObjectSize", "maxMessageSizeBytes", "maxWriteBatchSize",
	"logicalSessionTimeoutMinutes", "minWireVersion", "maxWireVersion", "localTime", "connectionId", "readOnly", "ok"}

func keys(t *testing.T, d bson.Raw) []string {
	t.Helper()
	es, err := d.Elements()
	require.NoError(t, err)
	var out []string
	for _, e := range es {
		out = append(out, e.Key())
	}
	return out
}

func TestMongoHelloHidesTopology(t *testing.T) {
	db := startDB(t, mongotest.Options{Hello: topology})
	g := listenGW(t, gwOpts{db: db})
	nc := g.conn(t)
	r := run(t, nc, 1, bson.D{{Key: "hello", Value: 1}, {Key: "$db", Value: "admin"},
		{Key: "saslSupportedMechs", Value: "admin.app"}, {Key: "compression", Value: bson.A{"zlib"}},
		{Key: "speculativeAuthenticate", Value: bson.D{{Key: "saslStart", Value: 1}}}})
	require.Equal(t, helloKeys, keys(t, r), "only the standalone fields")
	require.True(t, truthy(r, "isWritablePrimary"))
	v, _ := r.Lookup("maxWireVersion").AsInt64OK()
	require.Equal(t, int64(21), v, "the database's wire version")

	r = run(t, nc, 2, bson.D{{Key: "isMaster", Value: 1}, {Key: "$db", Value: "admin"}})
	require.Equal(t, append([]string{"ismaster"}, helloKeys...), keys(t, r))

	r = opQuery(t, nc, 3, bson.D{{Key: "isMaster", Value: 1}, {Key: "client", Value: bson.D{}}})
	require.True(t, truthy(r, "ismaster"), "an OP_QUERY handshake gets an OP_REPLY")
	require.Equal(t, append([]string{"ismaster"}, helloKeys...), keys(t, r))
	require.Equal(t, []string{"app"}, db.Logins(), "only the gateway's own login")
	require.Empty(t, db.Commands(), "the client's hello never reaches the database")
}

func TestMongoClientSASLRejected(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	g := listenGW(t, gwOpts{db: db})
	nc := g.conn(t)
	for i, cmd := range []bson.D{
		{{Key: "saslStart", Value: 1}, {Key: "mechanism", Value: "SCRAM-SHA-256"}, {Key: "payload", Value: bson.Binary{Data: []byte("n,,n=eve,r=x")}}, {Key: "$db", Value: "admin"}},
		{{Key: "saslContinue", Value: 1}, {Key: "conversationId", Value: 1}, {Key: "payload", Value: bson.Binary{}}, {Key: "$db", Value: "admin"}},
		{{Key: "authenticate", Value: 1}, {Key: "mechanism", Value: "MONGODB-X509"}, {Key: "$db", Value: "$external"}},
	} {
		r := run(t, nc, int32(i+1), cmd)
		require.Equal(t, "authentication is handled by werbot; remove credentials from the connection string", errmsg(t, r, 18))
		require.Equal(t, "AuthenticationFailed", stringOf(r, "codeName"))
	}
	okReply(t, run(t, nc, 9, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "admin"}}))
	require.Equal(t, []string{"app"}, db.Logins(), "the database sees only the gateway's SCRAM login as app")
	require.Equal(t, []string{"ping"}, db.Commands())
	es := g.closeAndEntries(t, nc)
	require.Len(t, es, 1, "client logins are not operations")
	require.Equal(t, `{"ping":1,"$db":"admin"}`, es[0].Text)
}

// opQuery sends an OP_QUERY of q on admin.$cmd and returns the document
// of its OP_REPLY.
func opQuery(t *testing.T, nc net.Conn, id int32, q bson.D) bson.Raw {
	t.Helper()
	doc, err := bson.Marshal(q)
	require.NoError(t, err)
	body := slices.Concat(le32(0), []byte("admin.$cmd\x00"), le32(0), le32(0xffffffff), doc)
	_, err = nc.Write(slices.Concat(le32(uint32(16+len(body))), le32(uint32(id)), le32(0), le32(2004), body)) //nolint:gosec // test frame
	require.NoError(t, err)
	var h [36]byte
	_, err = io.ReadFull(nc, h[:])
	require.NoError(t, err)
	require.Equal(t, []uint32{1, uint32(id), 1}, []uint32{binary.LittleEndian.Uint32(h[12:]), binary.LittleEndian.Uint32(h[8:]), //nolint:gosec // test id
		binary.LittleEndian.Uint32(h[32:])}, "an OP_REPLY to id with one document")
	out := make([]byte, binary.LittleEndian.Uint32(h[:])-36)
	_, err = io.ReadFull(nc, out)
	require.NoError(t, err)
	return out
}

func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

// mongo-driver accepts the gateway's hello as a standalone server and
// reports the client login refusal.
func TestMongoDriverHandshake(t *testing.T) {
	db := startDB(t, mongotest.Options{Hello: topology})
	g := listenGW(t, gwOpts{db: db})
	require.NoError(t, driver(t, g.addr, "").Ping(t.Context(), nil))
	require.Contains(t, db.Commands(), "ping")
	err := driver(t, g.addr, "eve:x@").Ping(t.Context(), nil)
	require.ErrorContains(t, err, "authentication is handled by werbot")
	wrong := passwordSecret("wrong-password")
	err = driver(t, listenGW(t, gwOpts{db: db, secret: &wrong}).addr, "").Ping(t.Context(), nil)
	require.ErrorContains(t, err, "werbot: connection to docs failed")
}
