// Package mongotest is an in-process fake MongoDB server for tests, on the
// gateway's own OP_MSG codec, with SCRAM-SHA-256 and X.509 logins.
package mongotest

import (
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/xdg-go/scram"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/connector/mongodb"
)

// Options configure a fake server.
type Options struct {
	// Users are the SCRAM-SHA-256 accounts, name to password; without any
	// every command runs without a login.
	Users map[string]string
	// Hello are fields set on (or added to) the default hello reply of a
	// standalone writable primary.
	Hello bson.D
	// Reply answers a command once logged in; nil answers {ok: 1}.
	Reply func(cmd bson.Raw) bson.Raw
	// TLS serves TLS; X.509 logins need a client certificate.
	TLS *tls.Config
	// Exhaust is how many replies with moreToCome precede the last one
	// when a command allows exhaust.
	Exhaust int
}

// Msg is a command the server received after the login.
type Msg struct {
	RequestID int32
	OpCode    int32 // OP_COMPRESSED when it came compressed
	Body      bson.Raw
	User      string // who the connection logged in as
}

// DB is a running fake server.
type DB struct {
	Addr   string
	o      Options
	scram  *scram.Server
	mu     sync.Mutex
	msgs   []Msg
	logins []string
	conns  int
	open   map[net.Conn]struct{}
}

// Start serves o on 127.0.0.1 until the test ends.
func Start(t testing.TB, o Options) *DB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if o.TLS != nil {
		ln = tls.NewListener(ln, o.TLS)
	}
	db := &DB{Addr: ln.Addr().String(), o: o, open: map[net.Conn]struct{}{}}
	creds := map[string]scram.StoredCredentials{}
	for user, pw := range o.Users {
		cl, err := scram.SHA256.NewClient(user, pw, "")
		if err != nil {
			t.Fatal(err)
		}
		if creds[user], err = cl.GetStoredCredentialsWithError(scram.KeyFactors{Salt: "werbot-fake-salt", Iters: 4096}); err != nil {
			t.Fatal(err)
		}
	}
	db.scram, _ = scram.SHA256.NewServer(func(user string) (scram.StoredCredentials, error) {
		c, ok := creds[user]
		if !ok {
			return c, errors.New("unknown user")
		}
		return c, nil
	})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			db.mu.Lock()
			db.conns++
			db.open[nc] = struct{}{}
			db.mu.Unlock()
			wg.Go(func() { db.serve(nc) })
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		db.CloseConns()
		wg.Wait()
	})
	return db
}

// CloseConns closes the open connections, as a server that shuts down does.
func (db *DB) CloseConns() {
	db.mu.Lock()
	defer db.mu.Unlock()
	for nc := range db.open {
		_ = nc.Close()
	}
}

// Msgs are the commands received after a login, in order.
func (db *DB) Msgs() []Msg {
	db.mu.Lock()
	defer db.mu.Unlock()
	return slices.Clone(db.msgs)
}

// Commands are the names of Msgs.
func (db *DB) Commands() []string {
	var out []string
	for _, m := range db.Msgs() {
		if e, err := m.Body.IndexErr(0); err == nil {
			out = append(out, e.Key())
		}
	}
	return out
}

// Logins are the users that logged in: the SCRAM user, or "x509" for a
// client certificate.
func (db *DB) Logins() []string {
	db.mu.Lock()
	defer db.mu.Unlock()
	return slices.Clone(db.logins)
}

// Conns is how many connections the server accepted.
func (db *DB) Conns() int {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.conns
}

// conn is one client connection.
type conn struct {
	db     *DB
	nc     net.Conn
	conv   *scram.ServerConversation
	authed bool
	user   string
}

func (db *DB) serve(nc net.Conn) {
	defer func() {
		db.mu.Lock()
		delete(db.open, nc)
		db.mu.Unlock()
		_ = nc.Close()
	}()
	c := &conn{db: db, nc: nc, authed: len(db.o.Users) == 0}
	for {
		m, err := mongodb.ReadMessage(nc)
		if err != nil {
			return
		}
		reply := c.answer(m)
		if m.Flags&mongodb.MoreToCome != 0 {
			continue
		}
		var out []byte
		id, to := int32(100), m.RequestID // an exhaust frame answers the one before it, as mongod chains them
		if m.Flags&mongodb.ExhaustAllowed != 0 {
			for range db.o.Exhaust {
				out = mongodb.AppendMsg(out, id, to, mongodb.MoreToCome, reply)
				id, to = id+1, id
			}
		}
		if _, err := nc.Write(mongodb.AppendMsg(out, id, to, 0, reply)); err != nil {
			return
		}
	}
}

// answer is the reply to m.
func (c *conn) answer(m mongodb.Message) bson.Raw {
	e, _ := m.Body.IndexErr(0)
	switch e.Key() {
	case "hello", "isMaster":
		return c.db.hello()
	case "saslStart", "saslContinue":
		return c.sasl(m.Body)
	case "authenticate":
		return c.x509(m.Body)
	}
	if !c.authed {
		return errorReply(13, "Unauthorized", "command requires authentication")
	}
	c.db.record(m, c.user)
	if c.db.o.Reply != nil {
		return c.db.o.Reply(m.Body)
	}
	return doc(bson.D{{Key: "ok", Value: 1.0}})
}

func (db *DB) record(m mongodb.Message, user string) {
	op := m.OpCode
	if m.Compressed {
		op = mongodb.OpCompressed
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	db.msgs = append(db.msgs, Msg{RequestID: m.RequestID, OpCode: op, Body: m.Body, User: user})
}

func (db *DB) login(user string) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.logins = append(db.logins, user)
}

// hello is the default hello of a standalone with Options.Hello applied.
func (db *DB) hello() bson.Raw {
	d := bson.D{{Key: "isWritablePrimary", Value: true}, {Key: "maxBsonObjectSize", Value: int32(16 << 20)},
		{Key: "maxMessageSizeBytes", Value: int32(48000000)}, {Key: "maxWriteBatchSize", Value: int32(100000)},
		{Key: "localTime", Value: bson.DateTime(time.Now().UnixMilli())}, {Key: "logicalSessionTimeoutMinutes", Value: int32(30)},
		{Key: "connectionId", Value: int32(7)}, {Key: "minWireVersion", Value: int32(0)}, {Key: "maxWireVersion", Value: int32(25)},
		{Key: "readOnly", Value: false}, {Key: "ok", Value: 1.0}}
	for _, f := range db.o.Hello {
		if i := slices.IndexFunc(d, func(e bson.E) bool { return e.Key == f.Key }); i >= 0 {
			d[i] = f
		} else {
			d = append(d, f)
		}
	}
	return doc(d)
}

// sasl runs the server side of a SCRAM-SHA-256 conversation.
func (c *conn) sasl(body bson.Raw) bson.Raw {
	if e, _ := body.IndexErr(0); e.Key() == "saslStart" {
		c.conv = c.db.scram.NewConversation()
	}
	_, payload, _ := body.Lookup("payload").BinaryOK()
	if c.conv == nil {
		return errorReply(17, "ProtocolError", "no SASL session state found")
	}
	resp, err := c.conv.Step(string(payload))
	if err != nil {
		return errorReply(18, "AuthenticationFailed", "Authentication failed.")
	}
	done := c.conv.Done()
	if done && c.conv.Valid() {
		c.authed, c.user = true, c.conv.Username()
		c.db.login(c.user)
	}
	return bson.Raw(bsoncore.NewDocumentBuilder().AppendInt32("conversationId", 1).AppendBoolean("done", done).
		AppendBinary("payload", 0, []byte(resp)).AppendDouble("ok", 1).Build())
}

// x509 logs in the client certificate of a TLS connection with
// MONGODB-X509 on $external.
func (c *conn) x509(body bson.Raw) bson.Raw {
	tc, ok := c.nc.(*tls.Conn)
	if mech, _ := body.Lookup("mechanism").StringValueOK(); mech != "MONGODB-X509" || !ok {
		return errorReply(18, "AuthenticationFailed", "Authentication failed.")
	}
	if db, _ := body.Lookup("$db").StringValueOK(); db != "$external" || len(tc.ConnectionState().PeerCertificates) == 0 {
		return errorReply(18, "AuthenticationFailed", "No verified subject name available from client")
	}
	c.authed, c.user = true, "x509"
	c.db.login(c.user)
	return doc(bson.D{{Key: "ok", Value: 1.0}})
}

func errorReply(code int32, name, msg string) bson.Raw {
	return doc(bson.D{{Key: "ok", Value: 0.0}, {Key: "errmsg", Value: msg}, {Key: "code", Value: code}, {Key: "codeName", Value: name}})
}

// doc is d marshalled; d is always marshallable here.
func doc(d bson.D) bson.Raw {
	b, err := bson.Marshal(d)
	if err != nil {
		panic(err)
	}
	return b
}
