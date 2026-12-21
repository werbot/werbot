package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/mcpserver"
)

// wire is a TCP proxy in front of a target: it keeps what the gateway sent and
// counts the connections that sent something (a health probe only connects).
type wire struct {
	addr  string
	mu    sync.Mutex
	sent  bytes.Buffer
	conns int
}

func newWire(t *testing.T, target string) *wire {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	w := &wire{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go w.pipe(c, target)
		}
	}()
	return w
}

func (w *wire) pipe(c net.Conn, target string) {
	defer c.Close() //nolint:errcheck // test proxy
	up, err := net.Dial("tcp", target)
	if err != nil {
		return
	}
	defer up.Close() //nolint:errcheck // test proxy
	go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
	buf := make([]byte, 32<<10)
	for first := true; ; first = false {
		n, err := c.Read(buf)
		if n > 0 {
			w.mu.Lock()
			_, _ = w.sent.Write(buf[:n])
			if first {
				w.conns++
			}
			w.mu.Unlock()
			if _, err := up.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// used is how many connections sent something.
func (w *wire) used() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.conns
}

// count is how often the gateway sent text.
func (w *wire) count(text string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Count(w.sent.Bytes(), []byte(text))
}

// refusedAfterWait runs call while another session of the agent holds the one
// slot of its run, then withdraw, which ends that session and so frees the
// slot. It returns the answer of call; both sessions on resource ended
// access_revoked, so the server did start the waiting one.
func (s *stack) refusedAfterWait(t *testing.T, resource uuid.UUID, withdraw func(), call func() string) string {
	t.Helper()
	open := func() int {
		return s.count(t, "SELECT count(*) FROM session WHERE resource_id = $1 AND agent_run_id IS NOT NULL AND ended_at IS NULL", resource)
	}
	require.Eventually(t, func() bool { return open() == 1 }, settle, 20*time.Millisecond, "the slot is taken")
	got := make(chan string, 1)
	go func() { got <- call() }()
	time.Sleep(200 * time.Millisecond)
	select {
	case answer := <-got:
		t.Fatalf("the call did not wait: %s", answer)
	default:
	}
	withdraw()
	answer := <-got
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 2, s.count(t, `SELECT count(*) FROM session WHERE resource_id = $1 AND agent_run_id IS NOT NULL
			AND end_reason = 'access_revoked'`, resource))
	}, 10*time.Second, 50*time.Millisecond)
	return answer
}

func (s *stack) unbind(t *testing.T, resource uuid.UUID) func() {
	return func() {
		_, err := s.sys.Exec(context.Background(), "DELETE FROM access_binding WHERE resource_id = $1", resource)
		require.NoError(t, err)
	}
}

// A command of an agent that waited for a slot does not reach the target when
// the access to it ended or the resource was locked during the wait.
func TestE2EAgentWaitingExecWithdrawn(t *testing.T) {
	for _, how := range []string{"binding deleted", "resource locked"} {
		t.Run(how, func(t *testing.T) {
			s := startStack(t)
			s.classRule(t, "sleep", "read")
			w := newWire(t, s.target.Addr)
			host, port := hostPort(t, w.addr)
			srv := s.createResource(t, s.gatewayID, "srv", "ssh", &sshv1.Config{Host: host, Port: port, Login: "root"}, s.target.Password, true)
			s.keyReady(t)
			s.createAgent(t, "waiter", &werbotv1.AgentLimits{MaxConcurrent: 1})
			_, p := s.cliLogin(t, false)
			withdraw := s.unbind(t, srv)
			if how == "resource locked" {
				alice := signIn(t, s.url, "alice@example.com")
				withdraw = func() { lock(t, alice, "resource", srv) }
			}
			m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "waiter"})
			before := w.used()
			go m.exec(t, "sleep 30")
			require.Eventually(t, func() bool { return w.used() == before+1 }, settle, 10*time.Millisecond,
				"positive control: a command reaches the target")

			var out mcpserver.ExecOutput
			s.refusedAfterWait(t, srv, withdraw, func() string { out = m.exec(t, "uname"); return out.Stdout })
			assert.Equal(t, "denied", out.Status)
			assert.Equal(t, "Access denied", out.Message)
			assert.Equal(t, before+1, w.used(), "no connection to the target for the waiting command")
		})
	}
}

// The same for a db_query: the database gets neither a login of the agent nor
// the query. The client has started already, so its connection closes without a text.
func TestE2EAgentWaitingQueryWithdrawn(t *testing.T) {
	s, _, p := agentStack(t)
	tg := newPGTarget(t)
	w := newWire(t, net.JoinHostPort(tg.cfg.GetHost(), strconv.Itoa(int(tg.cfg.GetPort()))))
	tg.cfg.Host, tg.cfg.Port = hostPort(t, w.addr)
	db := s.addDB(t, tg)
	_, _, err := s.startGateway(t, s.token) // its first health pass checks the agent credential
	require.NoError(t, err)
	s.readonlyStatus(t, db, "ok")
	s.denyDestructiveSQL(t, db, tg) // the snapshot with that status has reached the gateway
	s.createAgent(t, "waiter", &werbotv1.AgentLimits{MaxConcurrent: 1})
	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "waiter"})
	go m.call(t, "db_query", map[string]any{"resource": "db", "query": "SELECT pg_sleep(5)"})
	require.Eventually(t, func() bool { return w.count("SELECT pg_sleep(5)") > 0 }, settle, 10*time.Millisecond,
		"positive control: a query reaches the database")

	// the health checks log in as the same role, under a name of their own
	logins := func() int { return w.count(tg.cfg.GetAgentUsername()) - w.count("werbot agent_readonly check") }
	require.Equal(t, 1, logins())

	answer := s.refusedAfterWait(t, db, s.unbind(t, db), func() string {
		return toolText(m.call(t, "db_query", map[string]any{"resource": "db", "query": "SELECT 'waiting query'"}))
	})
	assert.Contains(t, answer, "unexpected EOF")
	assert.Equal(t, 1, logins(), "no login for the waiting query")
	assert.Zero(t, w.count("waiting query"))
	require.Eventually(t, func() bool { // the database notices a closed client after pg_sleep; dbtest drops it only then
		var n int
		err := tg.pool.QueryRow(context.Background(), "SELECT count(*) FROM pg_stat_activity WHERE usename = $1", tg.cfg.GetAgentUsername()).Scan(&n)
		return err == nil && n == 0
	}, 20*time.Second, 100*time.Millisecond)
}

// The same for a stream to an MCP upstream: it gets no request.
func TestE2EAgentWaitingMCPStreamWithdrawn(t *testing.T) {
	s, _, p := agentStack(t)
	up := mcptest.NewUpstream(t, mcptest.Options{JSONResponse: true})
	jira, port := s.addJira(t, s.gatewayID, &mcpv1.Config{Url: up.URL, CaPem: up.CAPEM, TrustAnnotations: true})
	s.resourceReady(t, "jira")
	s.createAgent(t, "waiter", &werbotv1.AgentLimits{MaxConcurrent: 1})
	run, err := p.ExchangeAgent(context.Background(), "waiter", "test", "")
	require.NoError(t, err)
	signer, err := run.Signer(context.Background())
	require.NoError(t, err)
	c, _, err := s.dial(s.gwSSH, "alice+jira", signer)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client

	// request sends one request named by its header through a stream of its own, which stays open.
	request := func(name string) (string, error) {
		conn, err := c.Dial("tcp", net.JoinHostPort("jira", strconv.Itoa(int(port))))
		if err != nil {
			return "", err
		}
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":%q,"version":"1"}}}`, name)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1/mcp", bytes.NewBufferString(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if err := req.Write(conn); err != nil {
			return "", err
		}
		b := make([]byte, 64)
		n, err := conn.Read(b)
		return string(b[:n]), err
	}
	reached := func(name string) bool {
		for _, h := range up.Hits() {
			if bytes.Contains(h.Body, []byte(name)) {
				return true
			}
		}
		return false
	}
	answer, err := request("holding-client")
	require.NoError(t, err)
	require.Contains(t, answer, "200 OK")
	require.True(t, reached("holding-client"), "positive control: a request reaches the upstream")

	s.refusedAfterWait(t, jira, s.unbind(t, jira), func() string {
		answer, err = request("waiting-client")
		return answer
	})
	require.Error(t, err, answer)
	assert.False(t, reached("waiting-client"), "the upstream got no request of the waiting stream")
}
