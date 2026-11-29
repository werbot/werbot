package redisconnector

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// denyDestructive denies destructive operations with message.
func denyDestructive(message string) gateway.SessionHooks {
	return gateway.SessionHooks{PDP: &connectortest.PDP{TextDependent: true, Rule: func(r gateway.AccessRequest) gateway.Decision {
		if slices.Contains(r.Classes, "destructive") {
			return gateway.Decision{Message: message, Reasons: []string{"command:c"}}
		}
		return gateway.Decision{Allow: true}
	}}}
}

func TestRedisClientAuthNeverReachesDB(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{})
	c := g.client(t)
	require.Equal(t, "+OK\r\n", c.do(t, "AUTH", "xuser", "ypass"), "AUTH is answered by the gateway")
	require.Equal(t, "%1\r\n$5\r\nproto\r\n:3\r\n", c.do(t, "HELLO", "3", "AUTH", "uuser", "ppass", "SETNAME", "n"))
	require.Equal(t, "+PONG\r\n", c.do(t, "PING"))
	require.NoError(t, c.close(t, g))
	require.Equal(t, []string{"AUTH app " + appPass, "HELLO 3 SETNAME n", "PING"}, f.texts())
	for _, s := range []string{"xuser", "ypass", "uuser", "ppass"} {
		if f.saw(s) {
			t.Fatal("a client credential reached the database")
		}
	}
	if strings.Contains(strings.Join(texts(g), "\n"), "ypass") {
		t.Fatal("a client credential reached the querylog")
	}
}

// TestRedisHelloAuthStripped: every AUTH option of HELLO, in any case and
// position, is removed before HELLO reaches the database (Ruling G5); an
// AUTH without both values is refused by the gateway.
func TestRedisHelloAuthStripped(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{})
	c := g.client(t)
	for _, args := range [][]string{
		{"hello", "3", "auth", "uuser", "ppass", "setname", "n"},
		{"HELLO", "3", "SETNAME", "n", "AUTH", "uuser", "ppass"},
		{"HELLO", "2", "AUTH", "uuser", "ppass", "AUTH", "uuser", "ppass"},
		{"HELLO", "3", "BOGUS", "AUTH", "uuser", "ppass"},
		{"HELLO", "AUTH", "uuser", "ppass"},
		{"HELLO", "AUTH", "uuser", "ppass", "SETNAME", "n"},
		{"HELLO", "SETNAME", "n", "Auth", "uuser", "ppass"},
		{"HELLO", "3", "SETNAME", "AUTH", "uuser", "ppass"},
	} {
		c.do(t, args...)
	}
	for _, args := range [][]string{{"HELLO", "3", "AUTH", "uuser"}, {"HELLO", "AUTH", "uuser"}, {"HELLO", "SETNAME", "n", "AUTH"}} {
		require.Equal(t, "-ERR werbot: HELLO AUTH needs a username and a password\r\n", c.do(t, args...))
	}
	require.NoError(t, c.close(t, g))
	require.Equal(t, []string{"AUTH app " + appPass, "hello 3 setname n", "HELLO 3 SETNAME n", "HELLO 2", "HELLO 3 BOGUS",
		"HELLO", "HELLO SETNAME n", "HELLO SETNAME n", "HELLO 3 SETNAME"}, f.texts())
	if f.saw("uuser") || f.saw("ppass") {
		t.Fatal("a HELLO credential reached the database")
	}
}

func TestRedisResetDenied(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{})
	c := g.client(t)
	require.Equal(t, "-ERR werbot: RESET is not supported\r\n", c.do(t, "RESET"))
	require.Equal(t, "-ERR werbot: CLIENT REPLY is not supported\r\n", c.do(t, "client", "reply", "off"))
	// no reply, or a stream of them, to a normal client: no slot fits
	for _, args := range [][]string{{"REPLCONF", "ACK", "0"}, {"replconf", "getack", "*"}, {"SYNC"}, {"PSYNC", "?", "-1"}} {
		require.Equal(t, "-ERR werbot: "+strings.ToUpper(args[0])+" is not supported\r\n", c.do(t, args...))
	}
	require.Equal(t, "-ERR werbot: SCRIPT DEBUG is not supported\r\n", c.do(t, "SCRIPT", "debug", "yes"))
	require.Equal(t, bulk("id=1 user=app db=0"), c.do(t, "CLIENT", "INFO"), "other CLIENT subcommands pass")
	require.Equal(t, "+PONG\r\n", c.do(t, "PING"))
	require.NoError(t, c.close(t, g))
	require.Equal(t, []string{"AUTH app " + appPass, "CLIENT INFO", "PING"}, f.texts())
}

func TestRedisPipelineDenialOrder(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{hooks: denyDestructive("no flush")})
	c := g.client(t)
	c.send(t, enc("SET", "a", "1")+enc("FLUSHALL")+enc("GET", "a")+enc("FLUSHALL")+enc("PING"))
	for _, want := range []string{"+OK\r\n", "-ERR werbot: query denied: no flush\r\n", "$1\r\n1\r\n",
		"-ERR werbot: query denied: no flush\r\n", "+PONG\r\n"} {
		require.Equal(t, want, c.read(t))
	}
	require.NoError(t, c.close(t, g))
	require.NotContains(t, f.texts(), "FLUSHALL")
	e := entryOf(t, g.rec.Entries(), "FLUSHALL")
	assert.Equal(t, "deny", e.Decision)
	assert.Equal(t, []string{"destructive"}, e.Classes)
}

func TestRedisMultiDeniedAborts(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{hooks: denyDestructive("no flush")})
	c := g.client(t)
	c.send(t, enc("MULTI")+enc("SET", "a", "1")+enc("FLUSHALL")+enc("EXEC")+enc("GET", "a"))
	for _, want := range []string{"+OK\r\n", "+QUEUED\r\n", "-ERR werbot: query denied: no flush\r\n",
		"-EXECABORT Transaction discarded because of previous errors.\r\n", "$-1\r\n"} {
		require.Equal(t, want, c.read(t))
	}
	c.send(t, enc("MULTI")+enc("SET", "a", "2")+enc("EXEC"))
	for _, want := range []string{"+OK\r\n", "+QUEUED\r\n", "*1\r\n+OK\r\n"} {
		require.Equal(t, want, c.read(t), "the next transaction runs")
	}
	require.NoError(t, c.close(t, g))
	assert.Equal(t, []string{"AUTH app " + appPass, "MULTI", "SET a 1", "DISCARD", "GET a", "MULTI", "SET a 2", "EXEC"}, f.texts())
}

// TestRedisSelectBarrier: SELECT is a barrier, the next command is judged
// in the new database; inside MULTI the gateway refuses it.
func TestRedisSelectBarrier(t *testing.T) {
	f := startFake(t)
	hooks := gateway.SessionHooks{PDP: &connectortest.PDP{TextDependent: true, Rule: func(r gateway.AccessRequest) gateway.Decision {
		if r.DBName == "1" && slices.Contains(r.Classes, "write") {
			return gateway.Decision{Message: "read only in 1"}
		}
		return gateway.Decision{Allow: true}
	}}}
	g := startGW(t, f.addr, gwOpts{hooks: hooks})
	c := g.client(t)
	c.send(t, enc("SET", "a", "0")+enc("SELECT", "1")+enc("SET", "a", "1")+enc("SELECT", "99")+enc("SET", "b", "1")+enc("SELECT", "0")+enc("SET", "c", "1"))
	for _, want := range []string{"+OK\r\n", "+OK\r\n", "-ERR werbot: query denied: read only in 1\r\n",
		"-ERR DB index is out of range\r\n", "-ERR werbot: query denied: read only in 1\r\n", "+OK\r\n", "+OK\r\n"} {
		require.Equal(t, want, c.read(t))
	}
	c.send(t, enc("MULTI")+enc("SELECT", "2")+enc("EXEC"))
	for _, want := range []string{"+OK\r\n", "-ERR werbot: SELECT inside MULTI is not supported\r\n",
		"-EXECABORT Transaction discarded because of previous errors.\r\n"} {
		require.Equal(t, want, c.read(t))
	}
	require.NoError(t, c.close(t, g))
	assert.NotContains(t, f.texts(), "SET a 1")
	assert.NotContains(t, f.texts(), "SELECT 2")
	assert.Equal(t, "0", entryOf(t, g.rec.Entries(), "SET c 1").DB)
}

// TestRedisCanonicalForwarding: the database gets the canonical RESP of
// the parsed args, never the client's bytes (Ruling G4); lengths Redis
// refuses end the session with a protocol error and reach nothing.
func TestRedisCanonicalForwarding(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{})
	c := g.client(t)
	c.send(t, "GET \"a b\"\r\n")
	require.Equal(t, "$-1\r\n", c.read(t))
	require.NoError(t, c.close(t, g))
	cmds := f.commands()
	require.Equal(t, "*2\r\n$3\r\nGET\r\n$3\r\na b\r\n", cmds[len(cmds)-1].raw)

	for _, raw := range []string{"*+1\r\n$4\r\nPING\r\n", "*1\r\n$04\r\nPING\r\n"} {
		c := g.client(t)
		c.send(t, raw)
		require.True(t, strings.HasPrefix(c.read(t), "-ERR Protocol error: "), "%q", raw)
		c.eof(t)
		require.Error(t, g.ended(t))
	}
	assert.Equal(t, []string{"AUTH app " + appPass, "GET a b", "AUTH app " + appPass, "AUTH app " + appPass}, f.texts())
}

func TestRedisRequestTooLarge(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{})
	c := g.client(t)
	c.send(t, enc("PING")+"*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$50331649\r\n")
	require.Equal(t, "+PONG\r\n", c.read(t))
	require.Equal(t, "-ERR werbot: request exceeds 50331648 bytes\r\n", c.read(t))
	c.eof(t)
	require.ErrorIs(t, g.ended(t), errTooLarge)
	assert.Equal(t, []string{"AUTH app " + appPass, "PING"}, f.texts(), "the database never gets the command")
	assert.True(t, slices.ContainsFunc(g.rec.Entries(), func(e dbproxy.Entry) bool {
		return e.Error == "werbot: request exceeds 50331648 bytes" && e.Decision == "deny"
	}), "the cut command is a querylog line with its error")
}

// TestRedisPushOutOfQueue: a RESP3 push frame goes to the client as it
// comes and takes no command's place.
func TestRedisPushOutOfQueue(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{hooks: denyDestructive("no")})
	c := g.client(t)
	c.do(t, "HELLO", "3")
	c.send(t, enc("PUSHPING")+enc("FLUSHALL")+enc("PING"))
	for _, want := range []string{">2\r\n$4\r\npush\r\n$1\r\nx\r\n", "+PONG\r\n", "-ERR werbot: query denied: no\r\n", "+PONG\r\n"} {
		require.Equal(t, want, c.read(t))
	}
	require.NoError(t, c.close(t, g))
}

// TestRedisRESP2SubscribeDenialCloses: after SUBSCRIBE the session passes
// the database's frames through as they come; a command the gateway would
// answer itself ends the session (Ruling G6).
func TestRedisRESP2SubscribeDenialCloses(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{hooks: denyDestructive("no")})
	c := g.client(t)
	c.send(t, enc("GET", "a")+enc("SUBSCRIBE", "news", "sport")+enc("PING"))
	for _, want := range []string{"$-1\r\n", "*3\r\n$9\r\nsubscribe\r\n$4\r\nnews\r\n:1\r\n",
		"*3\r\n$9\r\nsubscribe\r\n$5\r\nsport\r\n:2\r\n", "+PONG\r\n"} {
		require.Equal(t, want, c.read(t))
	}
	c.send(t, enc("FLUSHALL"))
	c.eof(t)
	require.NoError(t, g.ended(t))
	assert.Equal(t, "deny", entryOf(t, g.rec.Entries(), "FLUSHALL").Decision)
	assert.NotContains(t, f.texts(), "FLUSHALL")
}

// TestRedisRESP3SubscribeJournal: in RESP3 the SUBSCRIBE line is logged
// once every reply before it is sent, never with the next command's
// reply; a client that leaves then ends the session at once.
func TestRedisRESP3SubscribeJournal(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{})
	c := g.client(t)
	c.do(t, "HELLO", "3")
	c.send(t, enc("SUBSCRIBE", "news")+enc("GET", "nokey"))
	for _, want := range []string{">3\r\n$9\r\nsubscribe\r\n$4\r\nnews\r\n:1\r\n", "$-1\r\n"} {
		require.Equal(t, want, c.read(t))
	}
	start := time.Now()
	require.NoError(t, c.close(t, g))
	assert.Less(t, time.Since(start), time.Second, "no drain wait for the subscribe")
	e := entryOf(t, g.rec.Entries(), "SUBSCRIBE news")
	assert.Zero(t, e.Bytes)
	assert.Empty(t, e.Error)
}

// TestRedisBarrierClientLeaves: a client that leaves while a barrier
// waits for a reply that never comes ends the session after drainTimeout.
func TestRedisBarrierClientLeaves(t *testing.T) {
	old := drainTimeout
	drainTimeout = 50 * time.Millisecond
	t.Cleanup(func() { drainTimeout = old })
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{})
	c := g.client(t)
	c.send(t, enc("BLOCK")+enc("SELECT", "1"))
	require.Eventually(t, func() bool { return slices.Contains(f.texts(), "SELECT 1") }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, c.close(t, g))
}

func TestRedisUpstreamAuthFailure(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{secret: "wrong-" + appPass})
	c := g.client(t)
	require.Equal(t, "-ERR werbot: connection to cache failed\r\n", c.read(t))
	c.eof(t)
	err := g.ended(t)
	require.ErrorIs(t, err, errAuth)
	if strings.Contains(err.Error(), appPass) {
		t.Fatal("the session error holds the password")
	}
}

func TestRedisAgentNeedsUsername(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{cfg: func(c *redisv1.Config) { c.AgentUsername = "" }, hooks: agentHooks(nil)})
	c := g.client(t)
	require.Equal(t, "-ERR werbot: connection to cache failed\r\n", c.read(t))
	c.eof(t)
	require.ErrorIs(t, g.ended(t), errNoAgentUsername)
	assert.Empty(t, f.commands(), "no login without agent_username")
}

func texts(g *gw) []string {
	var out []string
	for _, e := range g.rec.Entries() {
		out = append(out, e.Text)
	}
	return out
}
