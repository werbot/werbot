package redisconnector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

const approvalURL = "https://werbot.test/requests?id=a1"

const pendingReply = "-ERR werbot: approval required a1: " + approvalURL + "; rerun after approval\r\n"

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

// askWrites asks for an approval of every write and allows it once approved.
func askWrites(r gateway.AccessRequest) gateway.Decision {
	if slices.Contains(r.Classes, "write") && !r.ApprovalGranted {
		return gateway.Decision{Message: "ask", Obligations: []string{gateway.ObligationApproval}}
	}
	return gateway.Decision{Allow: true}
}

// agentHooks are an agent's hooks: rule (nil allows), max_result_bytes 1024.
func agentHooks(rule func(gateway.AccessRequest) gateway.Decision) gateway.SessionHooks {
	return gateway.SessionHooks{PDP: &connectortest.PDP{TextDependent: true, Rule: rule},
		Limits: &gateway.AgentLimits{MaxRows: 1000, MaxResultBytes: 1024, MaxQueries: 1 << 20}}
}

func TestRedisApprovalRerun(t *testing.T) {
	f := startFake(t)
	a := &approver{status: "pending"}
	g := startGW(t, f.addr, gwOpts{hooks: gateway.SessionHooks{PDP: &connectortest.PDP{TextDependent: true, Rule: askWrites}, Approver: a}})
	c := g.client(t)
	require.Equal(t, pendingReply, c.do(t, "SET", "k", "v"), "the retry message goes as it is")
	require.False(t, f.saw("SET"), "a pending write never reaches the database")
	a.set("approved")
	require.Equal(t, "+OK\r\n", c.do(t, "SET", "k", "v"))
	require.NoError(t, c.close(t, g))
	require.Equal(t, []string{"-- database: 0\nSET k v", "-- database: 0\nSET k v"}, a.asked)
}

// TestRedisLargeArgsOpaque: args over 1 MiB in all are [opaque] by a cut
// text, which no approval may cover (Ruling G7).
func TestRedisLargeArgsOpaque(t *testing.T) {
	f := startFake(t)
	var classes []string
	var mu sync.Mutex
	a := &approver{status: "approved"}
	g := startGW(t, f.addr, gwOpts{hooks: gateway.SessionHooks{Approver: a, PDP: &connectortest.PDP{TextDependent: true, Rule: func(r gateway.AccessRequest) gateway.Decision {
		mu.Lock()
		classes = r.Classes
		mu.Unlock()
		return gateway.Decision{Message: "ask", Obligations: []string{gateway.ObligationApproval}}
	}}}})
	c := g.client(t)
	require.Equal(t, "-ERR werbot: query denied: query too long to approve (16384 bytes)\r\n",
		c.do(t, "SET", "k", strings.Repeat("v", 2<<20)))
	require.NoError(t, c.close(t, g))
	assert.Equal(t, []string{"opaque"}, classes)
	assert.Empty(t, a.asked, "the approvers are never asked")
	e := entryOf(t, g.rec.Entries(), "SET k "+strings.Repeat("v", 256)+"…")
	assert.Equal(t, "deny", e.Decision)
}

func TestRedisJournal(t *testing.T) {
	f := startFake(t)
	value := strings.Repeat("v", 300)
	g := startGW(t, f.addr, gwOpts{})
	c := g.client(t)
	c.do(t, "AUTH", "u", "p")
	c.do(t, "SET", "user:1", value)
	c.do(t, "SET", "user:2", "a b"+value)
	require.NoError(t, c.close(t, g))
	es := g.rec.Entries()
	entryOf(t, es, "AUTH [masked] [masked]")
	e := entryOf(t, es, "SET user:1 "+value[:256]+"…")
	assert.Equal(t, "command", e.Kind)
	assert.Equal(t, "0", e.DB)
	assert.Equal(t, "allow", e.Decision)
	assert.Positive(t, e.DurationUS)
	assert.Equal(t, int64(5), e.Bytes, "+OK\\r\\n")
	entryOf(t, es, `SET user:2 "a b`+value[:253]+`…"`)

	g = startGW(t, f.addr, gwOpts{cfg: func(c *redisv1.Config) { c.RecordValues = new(false) }})
	c = g.client(t)
	c.do(t, "SET", "user:1", value)
	require.NoError(t, c.close(t, g))
	entryOf(t, g.rec.Entries(), "SET user:1")
}

func TestRedisAgentResultLimit(t *testing.T) {
	f := startFake(t)
	f.set("big", bytes.Repeat([]byte("b"), 4096))
	f.set("small", []byte("s"))
	g := startGW(t, f.addr, gwOpts{hooks: agentHooks(nil), secret: agentPass})
	c := g.client(t)
	require.Equal(t, "-ERR werbot: result exceeds 1024 bytes\r\n", c.do(t, "GET", "big"))
	require.Equal(t, "$1\r\ns\r\n", c.do(t, "GET", "small"))
	require.NoError(t, c.close(t, g))
	assert.Equal(t, "agent", f.commands()[1].user, "an agent works as agent_username")
}

// TestRedisAgentMasking: an agent's replies are masked within its limit (Ruling O5).
func TestRedisAgentMasking(t *testing.T) {
	f := startFake(t)
	f.set("k", []byte("token="+appPass))
	h := agentHooks(nil)
	h.Mask = func(p []byte) []byte { return bytes.ReplaceAll(p, []byte(appPass), []byte("[masked]")) }
	g := startGW(t, f.addr, gwOpts{hooks: h, secret: agentPass})
	c := g.client(t)
	out := c.do(t, "GET", "k")
	require.NoError(t, c.close(t, g))
	if strings.Contains(out, appPass) {
		t.Fatal("the agent got the value unmasked")
	}
	require.Equal(t, bulk("token=[masked]"), out)
}

// writeHooks are an agent's hooks whose writes are approved and whose
// write credential is the app account's password; creds records the
// approval and SHA it was asked for.
func writeHooks(creds *[]string) gateway.SessionHooks {
	h := agentHooks(askWrites)
	h.Approver = &approver{status: "approved"}
	h.WriteCredential = func(_ context.Context, id string, sha [32]byte) (gateway.Secret, error) {
		if sha == sha256.Sum256([]byte("-- database: 3\nSET k v")) {
			*creds = append(*creds, id)
		}
		return gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(appPass)}, nil
	}
	return h
}

// TestRedisAgentApprovedWrite: an approved write of an agent runs on a
// connection of its own as the resource's username with the write
// credential, in the session's database; its reply takes its place and
// the agent's connection never sees it. Inside MULTI it is refused
// (Rulings G2, O2).
func TestRedisAgentApprovedWrite(t *testing.T) {
	f := startFake(t)
	var creds []string
	g := startGW(t, f.addr, gwOpts{hooks: writeHooks(&creds), secret: agentPass})
	c := g.client(t)
	c.send(t, enc("SELECT", "3")+enc("PING")+enc("SET", "k", "v")+enc("GET", "k"))
	for _, want := range []string{"+OK\r\n", "+PONG\r\n", "+OK\r\n", "$1\r\nv\r\n"} {
		require.Equal(t, want, c.read(t))
	}
	c.send(t, enc("MULTI")+enc("SET", "k", "w")+enc("EXEC"))
	for _, want := range []string{"+OK\r\n", "-ERR werbot: query denied: approved writes run outside a transaction\r\n",
		"-EXECABORT Transaction discarded because of previous errors.\r\n"} {
		require.Equal(t, want, c.read(t))
	}
	require.NoError(t, c.close(t, g))
	require.Equal(t, []string{"a1"}, creds, "the credential is released for exactly ApprovalText(op)")
	var side []fakeCmd
	for _, cmd := range f.commands() {
		if cmd.conn == 2 {
			side = append(side, cmd)
		}
		if cmd.conn == 1 && cmd.args[0] == "SET" {
			t.Fatal("the agent's connection got the write")
		}
	}
	require.Len(t, side, 3)
	assert.Equal(t, []string{"SELECT", "3"}, side[1].args)
	assert.Equal(t, fakeCmd{conn: 2, user: "app", raw: enc("SET", "k", "v"), args: []string{"SET", "k", "v"}}, side[2])
	e := entryOf(t, g.rec.Entries(), "SET k v")
	assert.Equal(t, "3", e.DB)
	assert.Equal(t, int64(5), e.Bytes)
}

// TestRedisAgentStateNotApproved: no approval covers an agent's command
// that changes the state of the connection it runs on: the gateway refuses
// it before asking (Ruling T7-c).
func TestRedisAgentStateNotApproved(t *testing.T) {
	f := startFake(t)
	a := &approver{status: "approved"}
	h := agentHooks(func(r gateway.AccessRequest) gateway.Decision {
		if !r.ApprovalGranted {
			return gateway.Decision{Message: "ask", Obligations: []string{gateway.ObligationApproval}}
		}
		return gateway.Decision{Allow: true}
	})
	h.Approver = a
	g := startGW(t, f.addr, gwOpts{hooks: h, secret: agentPass})
	c := g.client(t)
	for _, args := range [][]string{{"SELECT", "3"}, {"hello", "3"}, {"MULTI"}, {"WATCH", "k"}, {"CLIENT", "SETNAME", "x"},
		{"SUBSCRIBE", "ch"}, {"MONITOR"}} {
		require.Equal(t, "-ERR werbot: query denied: approved writes cannot change the session state\r\n", c.do(t, args...))
	}
	require.NoError(t, c.close(t, g))
	assert.Empty(t, a.asked, "the approver is never asked")
	assert.Equal(t, []string{"AUTH agent " + agentPass}, f.texts())
}

// TestRedisAgentApprovedWriteError: the database's error to an approved
// write is the querylog line's error.
func TestRedisAgentApprovedWriteError(t *testing.T) {
	f := startFake(t)
	var creds []string
	g := startGW(t, f.addr, gwOpts{hooks: writeHooks(&creds), secret: agentPass})
	c := g.client(t)
	require.Equal(t, "-ERR unknown command 'DEL'\r\n", c.do(t, "DEL", "k"))
	require.NoError(t, c.close(t, g))
	assert.Equal(t, "ERR unknown command 'DEL'", entryOf(t, g.rec.Entries(), "DEL k").Error)
}
