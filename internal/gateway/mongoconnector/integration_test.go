package mongoconnector

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// standPassword is the password of the stand's app and agent accounts
// (deploy/e2e/databases/init-mongo.js).
const standPassword = "werbot-stand-pw" //nolint:gosec // the stand's test accounts, not a credential

// standConfig is the stand's MongoDB 8 (rs0) that WERBOT_TEST_MONGO names
// (make e2e-databases); without it the test skips.
func standConfig(t *testing.T) *mongodbv1.Config {
	t.Helper()
	addr := os.Getenv("WERBOT_TEST_MONGO")
	if addr == "" {
		t.Skip("WERBOT_TEST_MONGO is not set (make e2e-databases)")
	}
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	p, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	return &mongodbv1.Config{Host: host, Port: uint32(p), ReplicaSet: "rs0", TlsMode: "disable", AuthDb: "admin",
		Username: "app", AgentUsername: "agent"}
}

// standGW is a gateway in front of the stand with secret and hooks.
func standGW(t *testing.T, secret string, hooks gateway.SessionHooks) *gw {
	t.Helper()
	s := passwordSecret(secret)
	return listenGW(t, gwOpts{config: standConfig(t), secret: &s, hooks: hooks})
}

// driver connects mongo-driver to the gateway at addr, with userinfo when
// not empty (user:password@).
func driver(t *testing.T, addr, userinfo string) *mongo.Client {
	t.Helper()
	c, err := mongo.Connect(options.Client().ApplyURI("mongodb://" + userinfo + addr + "/?directConnection=true").
		SetServerSelectionTimeout(2 * time.Second).SetTimeout(10 * time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Disconnect(context.Background()) })
	return c
}

func randomName(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "werbot_it_" + hex.EncodeToString(b)
}

func TestMongoClientsIntegration(t *testing.T) {
	g := standGW(t, standPassword, gateway.SessionHooks{})
	ctx := t.Context()
	c := driver(t, g.addr, "")
	db := c.Database(randomName(t))
	t.Cleanup(func() { _ = db.Drop(context.Background()) })
	_, err := db.Collection("users").InsertOne(ctx, bson.D{{Key: "_id", Value: 1}, {Key: "name", Value: "ann"}})
	require.NoError(t, err)
	_, err = db.Collection("orders").InsertOne(ctx, bson.D{{Key: "user", Value: 1}, {Key: "total", Value: 5}})
	require.NoError(t, err)
	var found []bson.M
	cur, err := db.Collection("users").Find(ctx, bson.D{{Key: "name", Value: "ann"}})
	require.NoError(t, err)
	require.NoError(t, cur.All(ctx, &found))
	require.Len(t, found, 1)
	cur, err = db.Collection("users").Aggregate(ctx, mongo.Pipeline{{{Key: "$lookup", Value: bson.D{{Key: "from", Value: "orders"},
		{Key: "localField", Value: "_id"}, {Key: "foreignField", Value: "user"}, {Key: "as", Value: "orders"}}}}})
	require.NoError(t, err)
	var joined []struct{ Orders []bson.M }
	require.NoError(t, cur.All(ctx, &joined))
	require.Len(t, joined[0].Orders, 1)

	hello, err := c.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Raw()
	require.NoError(t, err)
	for _, k := range []string{"hosts", "setName", "primary", "me"} {
		_, err := hello.LookupErr(k)
		require.Error(t, err, "hello carries %s", k)
	}

	err = driver(t, g.addr, "app:"+standPassword+"@").Ping(ctx, nil)
	require.ErrorContains(t, err, "authentication is handled by werbot")

	err = driver(t, standGW(t, "wrong-password", gateway.SessionHooks{}).addr, "").Ping(ctx, nil)
	require.ErrorContains(t, err, "werbot: connection to docs failed", "a resource credential the database refuses")

	agent := driver(t, standGW(t, standPassword, gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxResultBytes: 1 << 20, MaxQueries: 100}}).addr, "")
	n, err := agent.Database(db.Name()).Collection("users").CountDocuments(ctx, bson.D{})
	require.NoError(t, err)
	require.Equal(t, int64(1), n, "the agent reads as agent")
	_, err = agent.Database(db.Name()).Collection("users").InsertOne(ctx, bson.D{{Key: "x", Value: 1}})
	var ce mongo.CommandError
	require.ErrorAs(t, err, &ce)
	require.Equal(t, int32(13), ce.Code, "the database refuses the read-only account's write")
}

// A real server's exhaust getMore through the gateway: mongod chains the
// frames (each answers the one before it) and the client gets every batch.
func TestMongoExhaustIntegration(t *testing.T) {
	g := standGW(t, standPassword, gateway.SessionHooks{})
	db := driver(t, g.addr, "").Database(randomName(t))
	t.Cleanup(func() { _ = db.Drop(context.Background()) })
	_, err := db.Collection("t").InsertMany(t.Context(), []any{bson.D{{Key: "i", Value: 1}}, bson.D{{Key: "i", Value: 2}},
		bson.D{{Key: "i", Value: 3}}, bson.D{{Key: "i", Value: 4}}, bson.D{{Key: "i", Value: 5}}})
	require.NoError(t, err)

	nc := g.conn(t)
	r := run(t, nc, 1, bson.D{{Key: "find", Value: "t"}, {Key: "batchSize", Value: 1}, {Key: "$db", Value: db.Name()}})
	cursor, ok := r.Lookup("cursor", "id").Int64OK()
	require.True(t, ok && cursor != 0, r.String())
	require.NoError(t, mongotest.Send(nc, 2, mongodb.ExhaustAllowed, bson.D{{Key: "getMore", Value: cursor},
		{Key: "collection", Value: "t"}, {Key: "batchSize", Value: 1}, {Key: "$db", Value: db.Name()}}))
	frames, docs, id := 0, 0, int32(2)
	for more := true; more; frames++ {
		m, err := mongodb.ReadMessage(nc)
		require.NoError(t, err, "frame %d", frames)
		require.Equal(t, id, m.ResponseTo, "frame %d answers the frame before it", frames)
		okReply(t, m.Body)
		batch, _ := m.Body.Lookup("cursor", "nextBatch").Array().Values()
		docs, id, more = docs+len(batch), m.RequestID, m.Flags&mongodb.MoreToCome != 0
	}
	require.GreaterOrEqual(t, frames, 2, "an exhaust stream")
	require.Equal(t, 4, docs, "every batch after the first")
	okReply(t, run(t, nc, 3, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "admin"}}))
}
