package mongoconnector

import (
	"bytes"
	"compress/zlib"
	"io"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

var drop = bson.D{{Key: "drop", Value: "users"}, {Key: "$db", Value: "app"}}

func TestMongoDeniedReply(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	g := listenGW(t, gwOpts{db: db, hooks: gateway.SessionHooks{PDP: denyClasses("destructive")}})
	nc := g.conn(t)
	r := run(t, nc, 41, drop)
	require.Equal(t, "werbot: query denied: not allowed (destructive)", errmsg(t, r, 13), "the reply answers requestID 41")
	require.Equal(t, "Unauthorized", stringOf(r, "codeName"))

	require.NoError(t, mongotest.Send(nc, 42, mongodb.MoreToCome, drop)) // no reply under moreToCome
	okReply(t, run(t, nc, 43, bson.D{{Key: "find", Value: "users"}, {Key: "$db", Value: "app"}}))
	require.Equal(t, []string{"find"}, db.Commands(), "the database never gets a denied command")
	es := g.closeAndEntries(t, nc)
	require.Len(t, es, 3)
	for _, e := range es[:2] {
		require.Equal(t, []string{"deny", "werbot: query denied: not allowed (destructive)", "command", "app", "destructive"},
			[]string{e.Decision, e.Error, e.Kind, e.DB, strings.Join(e.Classes, ",")})
	}
	require.Equal(t, "allow", es[2].Decision)
}

// refusal is a command and the client's text of its refusal.
type refusal struct {
	cmd  bson.D
	want string
}

// checkAllowed runs refused and then passed in a session with
// allowed_databases allowed: only passed reach the database.
func checkAllowed(t *testing.T, allowed []string, refused []refusal, passed []bson.D) {
	t.Helper()
	db := startDB(t, mongotest.Options{})
	g := listenGW(t, gwOpts{db: db, cfg: func(c *mongodbv1.Config) { c.AllowedDatabases = allowed }})
	nc := g.conn(t)
	for i, c := range refused {
		require.Equal(t, c.want, errmsg(t, run(t, nc, int32(i+1), c.cmd), 13), c.cmd)
	}
	require.Empty(t, db.Commands(), "no refused command reaches the database")
	var names []string
	for i, cmd := range passed {
		okReply(t, run(t, nc, int32(100+i), cmd))
		names = append(names, cmd[0].Key)
	}
	require.Equal(t, names, db.Commands())
}

func TestMongoAllowedDatabases(t *testing.T) {
	checkAllowed(t, []string{"app"}, []refusal{
		{bson.D{{Key: "find", Value: "t"}, {Key: "$db", Value: "other"}}, "werbot: database other is not allowed"},
		{bson.D{{Key: "aggregate", Value: "t"}, {Key: "pipeline", Value: bson.A{bson.D{{Key: "$out", Value: bson.D{{Key: "db", Value: "other"}, {Key: "coll", Value: "x"}}}}}},
			{Key: "cursor", Value: bson.D{}}, {Key: "$db", Value: "app"}}, "werbot: database other is not allowed"},
		{bson.D{{Key: "find", Value: "t"}, {Key: "filter", Value: bson.D{{Key: "$where", Value: "1"}}}, {Key: "$db", Value: "app"}},
			"werbot: query denied: database check unavailable: opaque command find"},
		{bson.D{{Key: "dbStats", Value: 1}, {Key: "$db", Value: "admin"}}, "werbot: database admin is not allowed"},
	}, []bson.D{
		{{Key: "find", Value: "t"}, {Key: "$db", Value: "app"}},
		{{Key: "buildInfo", Value: 1}, {Key: "$db", Value: "admin"}},
	})
}

// bulkWriteTo is a bulkWrite insert into the namespace ns.
func bulkWriteTo(ns string) bson.D {
	return bson.D{{Key: "bulkWrite", Value: 1}, {Key: "ops", Value: bson.A{bson.D{{Key: "insert", Value: 0}, {Key: "document", Value: bson.D{}}}}},
		{Key: "nsInfo", Value: bson.A{bson.D{{Key: "ns", Value: ns}}}}, {Key: "$db", Value: "admin"}}
}

func renameTo(from, to string) bson.D {
	return bson.D{{Key: "renameCollection", Value: from}, {Key: "to", Value: to}, {Key: "$db", Value: "admin"}}
}

// Namespaces outside $db (Ruling G12, T4-a): renameCollection's source and
// target, bulkWrite's nsInfo; unknown and opaque commands are refused.
func TestMongoAllowedDatabasesNamespaces(t *testing.T) {
	checkAllowed(t, []string{"app"}, []refusal{
		{renameTo("app.a", "app.b"), "werbot: database admin is not allowed"},
		{bulkWriteTo("other.t"), "werbot: database other is not allowed"},
		{bson.D{{Key: "applyOps", Value: bson.A{}}, {Key: "$db", Value: "app"}}, "werbot: query denied: database check unavailable: unknown command applyOps"},
		{bson.D{{Key: "explain", Value: bson.D{{Key: "applyOps", Value: bson.A{}}}}, {Key: "$db", Value: "app"}},
			"werbot: query denied: database check unavailable: opaque command explain"},
	}, []bson.D{bulkWriteTo("app.t")})
	checkAllowed(t, []string{"app", "admin"}, []refusal{
		{renameTo("app.a", "other.b"), "werbot: database other is not allowed"},
		{renameTo("other.a", "app.b"), "werbot: database other is not allowed"},
	}, []bson.D{renameTo("app.a", "app.b")})
}

// msgBody is the OP_MSG body (flags and one body section) of cmd.
func msgBody(t *testing.T, cmd bson.D) []byte {
	t.Helper()
	doc, err := bson.Marshal(cmd)
	require.NoError(t, err)
	return slices.Concat(le32(0), []byte{0}, doc)
}

// compressed is an OP_COMPRESSED zlib frame of the OP_MSG of cmd.
func compressed(t *testing.T, id int32, cmd bson.D) []byte {
	t.Helper()
	body := msgBody(t, cmd)
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	_, _ = w.Write(body)
	require.NoError(t, w.Close())
	payload := slices.Concat(le32(2013), le32(uint32(len(body))), []byte{2}, z.Bytes())                 //nolint:gosec // test frame
	return slices.Concat(le32(uint32(16+len(payload))), le32(uint32(id)), le32(0), le32(2012), payload) //nolint:gosec // test frame
}

func TestMongoCompressedChecked(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	g := listenGW(t, gwOpts{db: db, hooks: gateway.SessionHooks{PDP: denyClasses("destructive")}})
	nc := g.conn(t)
	_, err := nc.Write(compressed(t, 7, drop))
	require.NoError(t, err)
	m, err := mongodb.ReadMessage(nc)
	require.NoError(t, err)
	require.Equal(t, int32(7), m.ResponseTo)
	require.Equal(t, "werbot: query denied: not allowed (destructive)", errmsg(t, m.Body, 13), "judged as the inner command")

	_, err = nc.Write(compressed(t, 8, bson.D{{Key: "find", Value: "users"}, {Key: "$db", Value: "app"}}))
	require.NoError(t, err)
	m, err = mongodb.ReadMessage(nc)
	require.NoError(t, err)
	okReply(t, m.Body)
	got := db.Msgs()
	require.Len(t, got, 1)
	require.Equal(t, []any{int32(8), mongodb.OpMsg}, []any{got[0].RequestID, got[0].OpCode},
		"the database gets the inflated OP_MSG with the client's requestID")
}

func TestMongoLegacyOpcodesRejected(t *testing.T) {
	for _, op := range []uint32{2001, 2002, 2005, 2006, 2007, 1} {
		db := startDB(t, mongotest.Options{})
		g := listenGW(t, gwOpts{db: db})
		nc := g.conn(t)
		body := slices.Concat(le32(0), []byte("app.t\x00"), msgBody(t, bson.D{{Key: "x", Value: 1}}))
		_, err := nc.Write(slices.Concat(le32(uint32(16+len(body))), le32(1), le32(0), le32(op), body)) //nolint:gosec // test frame
		require.NoError(t, err)
		requireClosed(t, nc)
		require.ErrorIs(t, g.serveErr(t), mongodb.ErrRejected, op)
		es := g.entries()
		require.Len(t, es, 1)
		require.Equal(t, "deny", es[0].Decision)
		require.Contains(t, es[0].Error, "opcode")
		require.Empty(t, db.Commands())
	}
}

// requireClosed reads nc to its end: the gateway closed it without a reply.
func requireClosed(t *testing.T, nc net.Conn) {
	t.Helper()
	n, err := io.Copy(io.Discard, nc)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestMongoMessageTooLarge(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	g := listenGW(t, gwOpts{db: db})
	nc := g.conn(t)
	_, err := nc.Write(slices.Concat(le32(48<<20+1), le32(1), le32(0), le32(2013))) // the header alone
	require.NoError(t, err)
	requireClosed(t, nc)
	require.ErrorIs(t, g.serveErr(t), mongodb.ErrRejected, "closed before the body arrives")
	require.Empty(t, db.Commands())
}

func TestMongoMoreToComeForwarded(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	g := listenGW(t, gwOpts{db: db})
	nc := g.conn(t)
	require.NoError(t, mongotest.Send(nc, 1, mongodb.MoreToCome, bson.D{{Key: "insert", Value: "t"}, {Key: "documents", Value: bson.A{bson.D{}}},
		{Key: "writeConcern", Value: bson.D{{Key: "w", Value: 0}}}, {Key: "$db", Value: "app"}}))
	okReply(t, run(t, nc, 2, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}}))
	require.Equal(t, []string{"insert", "ping"}, db.Commands(), "an unacknowledged write is forwarded, its reply never awaited")
	require.Len(t, g.closeAndEntries(t, nc), 2)
}

func TestMongoJournal(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	g := listenGW(t, gwOpts{db: db, hooks: gateway.SessionHooks{PDP: &connectortest.PDP{TextDependent: true}}})
	nc := g.conn(t)
	okReply(t, run(t, nc, 1, bson.D{{Key: "find", Value: "users"}, {Key: "filter", Value: bson.D{{Key: "age", Value: bson.D{{Key: "$gt", Value: 30}}}}},
		{Key: "lsid", Value: bson.D{{Key: "id", Value: bson.Binary{Subtype: 4, Data: make([]byte, 16)}}}}, {Key: "$db", Value: "app"}}))
	long := strings.Repeat("x", 5<<10)
	okReply(t, run(t, nc, 2, bson.D{{Key: "count", Value: "users"}, {Key: "query", Value: bson.D{{Key: "name", Value: long}}}, {Key: "$db", Value: "app"}}))
	okReply(t, run(t, nc, 3, bson.D{{Key: "createUser", Value: "bob"}, {Key: "pwd", Value: marker}, {Key: "roles", Value: bson.A{}}, {Key: "$db", Value: "app"}}))
	es := g.closeAndEntries(t, nc)
	find := entryOf(t, es, "find")
	require.Equal(t, `{"find":"users","filter":{"age":{"$gt":30}},"$db":"app"}`, find.Text)
	require.Equal(t, []string{"command", "app", "allow", "read"}, []string{find.Kind, find.DB, find.Decision, strings.Join(find.Classes, ",")})
	require.Equal(t, []string{"app.users"}, find.Tables)
	require.Positive(t, find.Bytes)
	count := entryOf(t, es, "count")
	require.Len(t, count.Text, 4096+len("…"))
	require.True(t, strings.HasSuffix(count.Text, "…"))
	require.Empty(t, count.Full, "classes known at the check: the whole text is not kept")
	require.Equal(t, []string{"read"}, count.Classes)
	user := entryOf(t, es, "createUser")
	require.Contains(t, user.Text, `"pwd":"[masked]"`)
	for _, e := range es {
		if strings.Contains(e.Text, marker) || strings.Contains(e.Full, marker) {
			t.Fatal("the password reached the querylog")
		}
	}
}
