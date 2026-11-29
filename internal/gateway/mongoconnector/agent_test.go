package mongoconnector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

const approvalURL = "https://werbot.test/requests?id=a1"

const pendingText = "werbot: approval required a1: " + approvalURL + "; rerun after approval"

// approver answers every request with a ticket of status and records the
// texts it was asked to approve.
type approver struct {
	mu     sync.Mutex
	status string
	asked  []string
}

func (a *approver) RequestApproval(_ context.Context, command string, _, _ []string) (gateway.ApprovalTicket, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, command)
	return gateway.ApprovalTicket{ID: "a1", URL: approvalURL, Status: a.status}, nil
}

func (a *approver) set(status string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status = status
}

func (a *approver) commands() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.asked...)
}

// askWrites asks for an approval of every write and allows it once approved.
func askWrites(r gateway.AccessRequest) gateway.Decision {
	for _, c := range r.Classes {
		if c == "write" && !r.ApprovalGranted {
			return gateway.Decision{Message: "ask", Obligations: []string{gateway.ObligationApproval}}
		}
	}
	return gateway.Decision{Allow: true}
}

var insert = bson.D{{Key: "insert", Value: "t"}, {Key: "documents", Value: bson.A{bson.D{{Key: "a", Value: 1}}}}, {Key: "$db", Value: "app"}}

const insertText = `{"insert":"t","documents":1,"$db":"app"}`

func TestMongoApprovalRerun(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	a := &approver{status: "pending"}
	g := listenGW(t, gwOpts{db: db, hooks: gateway.SessionHooks{PDP: &connectortest.PDP{TextDependent: true, Rule: askWrites}, Approver: a}})
	nc := g.conn(t)
	require.Equal(t, pendingText, errmsg(t, run(t, nc, 1, insert), 13), "the retry message as is")
	require.Empty(t, db.Commands())
	require.Equal(t, []string{"-- database: app\n" + insertText}, a.commands())
	a.set("approved")
	okReply(t, run(t, nc, 2, insert))
	require.Equal(t, []string{"insert"}, db.Commands(), "a person reruns the approved command in the session")
	require.Equal(t, "app", db.Msgs()[0].User)
	es := g.closeAndEntries(t, nc)
	require.Equal(t, []string{"deny", "allow"}, []string{es[0].Decision, es[1].Decision})
	require.Equal(t, pendingText, es[0].Error)
}

// writer releases the credential pw for approved writes and records the
// approval and text SHA it was asked for.
type writer struct {
	mu    sync.Mutex
	pw    string
	asked []string
}

func (w *writer) credential(_ context.Context, id string, sha [32]byte) (gateway.Secret, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked = append(w.asked, id+":"+string(sha[:]))
	return passwordSecret(w.pw), nil
}

func (w *writer) calls() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.asked...)
}

var agentLimits = gateway.AgentLimits{MaxResultBytes: 1 << 20, MaxQueries: 100}

// agentHooks are the hooks of an agent session with limits that asks for
// approvals of writes.
func agentHooks(a *approver, w *writer, limits gateway.AgentLimits, mask func([]byte) []byte) gateway.SessionHooks {
	return gateway.SessionHooks{PDP: &connectortest.PDP{TextDependent: true, Rule: askWrites}, Approver: a, WriteCredential: w.credential, Limits: &limits, Mask: mask}
}

// writeSecret is the primary password an approval releases; only the side
// connection may use it.
const writeSecret = "werbot-write-secret-41d9" //nolint:gosec // a test password

func TestMongoAgentApprovedWrite(t *testing.T) {
	db := startDB(t, mongotest.Options{Users: map[string]string{"agent": marker, "app": writeSecret}})
	a, w := &approver{status: "approved"}, &writer{pw: writeSecret}
	g := listenGW(t, gwOpts{db: db, hooks: agentHooks(a, w, agentLimits, nil)})
	nc := g.conn(t)
	r := run(t, nc, 3, insert)
	okReply(t, r)
	sum := sha256.Sum256([]byte("-- database: app\n" + insertText))
	require.Equal(t, []string{"a1:" + string(sum[:])}, w.calls(), "the credential of exactly the approved text")
	msgs := db.Msgs()
	require.Len(t, msgs, 1)
	require.Equal(t, []any{"insert", "app", int32(3)}, []any{db.Commands()[0], msgs[0].User, msgs[0].RequestID},
		"the write runs on a side connection as app; the agent's connection never sees it")
	require.Equal(t, []string{"agent", "app"}, db.Logins())

	for i, txn := range []bson.E{{Key: "txnNumber", Value: int64(1)}, {Key: "autocommit", Value: false}, {Key: "startTransaction", Value: true}} {
		cmd := append(bson.D{}, insert...)
		cmd = append(cmd, txn)
		require.Equal(t, "werbot: query denied: approved writes run outside a transaction", errmsg(t, run(t, nc, int32(10+i), cmd), 13))
	}
	require.Len(t, a.commands(), 1, "no ticket for a write that cannot run")
	okReply(t, run(t, nc, 20, bson.D{{Key: "find", Value: "t"}, {Key: "$db", Value: "app"}}))
	require.Equal(t, "agent", db.Msgs()[1].User, "reads stay on the agent's connection")
}

func TestMongoAgentWriteNotReleased(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	g := listenGW(t, gwOpts{db: db, hooks: gateway.SessionHooks{PDP: &connectortest.PDP{TextDependent: true, Rule: askWrites}, Approver: &approver{status: "approved"},
		Limits: &agentLimits}})
	require.Equal(t, "werbot: query denied: write not approved", errmsg(t, run(t, g.conn(t), 1, insert), 13))
	require.Empty(t, db.Commands())
}

// bigReply answers find with a document of a string of n bytes holding marker.
func bigReply(n int) func(bson.Raw) bson.Raw {
	return func(cmd bson.Raw) bson.Raw {
		if e, _ := cmd.IndexErr(0); e.Key() != "find" {
			return bson.Raw(mustMarshal(bson.D{{Key: "ok", Value: 1.0}}))
		}
		s := marker + strings.Repeat("x", max(0, n-len(marker)))
		return mustMarshal(bson.D{{Key: "cursor", Value: bson.D{{Key: "firstBatch", Value: bson.A{bson.D{{Key: "v", Value: s},
			{Key: "nested", Value: bson.A{bson.D{{Key: "k", Value: marker}}}}}}}, {Key: "id", Value: int64(0)}}}, {Key: "ok", Value: 1.0}})
	}
}

func mustMarshal(d bson.D) []byte {
	b, err := bson.Marshal(d)
	if err != nil {
		panic(err)
	}
	return b
}

var find = bson.D{{Key: "find", Value: "t"}, {Key: "$db", Value: "app"}}

func TestMongoAgentResultLimit(t *testing.T) {
	db := startDB(t, mongotest.Options{Reply: bigReply(4 << 10)})
	limits := agentLimits
	limits.MaxResultBytes = 1024
	g := listenGW(t, gwOpts{db: db, hooks: agentHooks(&approver{}, &writer{}, limits, nil)})
	nc := g.conn(t)
	require.Equal(t, "werbot: result exceeds 1024 bytes", errmsg(t, run(t, nc, 5, find), 13), "the cut answers requestID 5")
	okReply(t, run(t, nc, 6, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}}))
	e := entryOf(t, g.closeAndEntries(t, nc), "find")
	require.Equal(t, "werbot: result exceeds 1024 bytes", e.Error)
}

func maskMarker(p []byte) []byte { return bytes.ReplaceAll(p, []byte(marker), []byte("[masked]")) }

func TestMongoAgentMasking(t *testing.T) {
	db := startDB(t, mongotest.Options{Reply: bigReply(100)})
	g := listenGW(t, gwOpts{db: db, hooks: agentHooks(&approver{}, &writer{}, agentLimits, maskMarker)})
	r := run(t, g.conn(t), 1, find)
	if bytes.Contains(r, []byte(marker)) {
		t.Fatal("the reply reaches the agent unmasked")
	}
	require.Contains(t, r.String(), `"k": "[masked]"`, "nested strings are masked")

	g = listenGW(t, gwOpts{db: db, hooks: gateway.SessionHooks{Mask: maskMarker}}) // a person with masking: no limit
	r = run(t, g.conn(t), 1, find)
	if bytes.Contains(r, []byte(marker)) {
		t.Fatal("the reply reaches a masked person unmasked")
	}
}

// readChain reads n frames of an exhaust stream answering request id:
// each frame answers the one before it, as mongod chains them; all but
// the last have moreToCome.
func readChain(t *testing.T, nc net.Conn, id int32, n int) []mongodb.Message {
	t.Helper()
	var out []mongodb.Message
	for i := range n {
		m, err := mongodb.ReadMessage(nc)
		require.NoError(t, err)
		require.Equal(t, id, m.ResponseTo, "frame %d answers the frame before it", i)
		require.Equal(t, i < n-1, m.Flags&mongodb.MoreToCome != 0, "frame %d", i)
		out, id = append(out, m), m.RequestID
	}
	return out
}

func TestMongoExhaust(t *testing.T) {
	db := startDB(t, mongotest.Options{Exhaust: 2, Reply: bigReply(600)})
	for name, h := range map[string]gateway.SessionHooks{"person": {}, "agent": agentHooks(&approver{}, &writer{}, agentLimits, maskMarker)} {
		t.Run(name, func(t *testing.T) {
			g := listenGW(t, gwOpts{db: db, hooks: h})
			nc := g.conn(t)
			require.NoError(t, mongotest.Send(nc, 9, mongodb.ExhaustAllowed, find))
			for _, m := range readChain(t, nc, 9, 3) {
				okReply(t, m.Body)
			}
			okReply(t, run(t, nc, 10, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}}))
			require.Len(t, g.closeAndEntries(t, nc), 2, "one line per command")
		})
	}

	limits := agentLimits
	limits.MaxResultBytes = 1500 // two frames fit
	db = startDB(t, mongotest.Options{Exhaust: 3, Reply: bigReply(600)})
	g := listenGW(t, gwOpts{db: db, hooks: agentHooks(&approver{}, &writer{}, limits, nil)})
	nc := g.conn(t)
	require.NoError(t, mongotest.Send(nc, 11, mongodb.ExhaustAllowed, find))
	frames := readChain(t, nc, 11, 3)
	require.Equal(t, "werbot: result exceeds 1500 bytes", errmsg(t, frames[2].Body, 13), "the cut answers the last frame sent and ends the stream")
	require.ErrorContains(t, g.serveErr(t), "result exceeds 1500 bytes", "a stream cut mid-way ends the session")
}

func TestMongoOpaqueNotApprovable(t *testing.T) {
	db := startDB(t, mongotest.Options{})
	a := &approver{status: "approved"}
	ask := &connectortest.PDP{TextDependent: true, Rule: func(r gateway.AccessRequest) gateway.Decision {
		if r.ApprovalGranted {
			return gateway.Decision{Allow: true}
		}
		return gateway.Decision{Message: "ask", Obligations: []string{gateway.ObligationApproval}}
	}}
	g := listenGW(t, gwOpts{db: db, hooks: gateway.SessionHooks{PDP: ask, Approver: a}})
	nc := g.conn(t)
	big := bson.D{{Key: "insert", Value: "t"}, {Key: "comment", Value: strings.Repeat("y", 2<<20)}, {Key: "$db", Value: "app"}}
	require.Equal(t, "werbot: query denied: query too long to approve (16384 bytes)", errmsg(t, run(t, nc, 1, big), 13))
	bad := bson.D{{Key: "insert", Value: "t"}, {Key: "comment", Value: "\xff"}, {Key: "$db", Value: "app"}}
	require.Equal(t, "werbot: query denied: not allowed (opaque)", errmsg(t, run(t, nc, 2, bad), 13),
		"a text the gateway cannot build is opaque and shares no approval")
	require.Empty(t, a.commands())
	require.Empty(t, db.Commands())
	for _, e := range g.closeAndEntries(t, nc) {
		require.Equal(t, `{"insert": `+dbproxy.Truncated+`}`, e.Text)
	}
}
