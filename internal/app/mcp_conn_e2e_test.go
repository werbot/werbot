package app

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// The commands of an agent on a pool that has the relay alone take one open of
// it, one after another and at once. Every tool call still has its own
// session with its exit code, output hash and recording, and short commands,
// as many at once as the default limit of open sessions, are never refused.
func TestE2EAgentCallsShareRelayConnection(t *testing.T) {
	s := startStack(t)
	s.addResource(t, "srv", "ssh")
	home, p := s.cliLogin(t, false)
	s.certReady(t, home, p) // straight to the gateway: no relay open
	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})

	calls := 0
	for _, atOnce := range []int{1, 2, agentic.DefaultMaxConcurrent} {
		var wg sync.WaitGroup
		for range atOnce {
			wg.Go(func() {
				for range 10 {
					assert.Equal(t, "Linux\n", m.exec(t, "uname").Stdout, "%d at once", atOnce)
				}
			})
		}
		wg.Wait()
		calls += 10 * atOnce
	}

	assert.Equal(t, 1, s.count(t, "SELECT sum(count) FROM rate_limit WHERE key LIKE 'relay:%'"), "relay opens")
	run := s.agentRun(t)
	require.EventuallyWithT(t, func(c *assert.CollectT) { // the gateway reports an end after the client saw the result
		assert.Equal(c, calls, s.count(t, `SELECT count(DISTINCT s.tool_call_id) FROM session s
			JOIN agent_tool_call a ON a.id = s.tool_call_id AND a.run_id = s.agent_run_id
			JOIN recording r ON r.session_id = s.id
			WHERE s.agent_run_id = $1 AND s.transport = 'relay' AND s.end_reason = 'closed' AND s.exit_code = 0 AND s.output_sha256 IS NOT NULL`, run))
	}, 10*time.Second, 100*time.Millisecond)
	assert.Equal(t, calls, s.count(t, "SELECT count(*) FROM session WHERE agent_run_id = $1", run))
}

// A gateway instance that drains keeps the command that runs on it, while the
// next commands of the agent go to the other instance, each once.
func TestE2EAgentLeavesDrainingGateway(t *testing.T) {
	s, _, p := agentStack(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serveCtx, stop := context.WithCancel(context.Background())
	defer stop()
	require.NoError(t, runUntilUp(t, func(ctx context.Context, reg *metrics.Registry) error {
		defer context.AfterFunc(ctx, stop)()
		return gateway.Serve(serveCtx, gateway.Config{ServerURL: s.url, JoinToken: s.token, DataDir: t.TempDir(), Name: "gw-drained",
			IdleTimeout: time.Minute, DrainTimeout: 20 * time.Second, MaxSessions: 100, Metrics: reg}, ln, slog.New(slog.DiscardHandler))
	}))
	var mu sync.Mutex
	var dialed []string
	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e", Dial: func(ctx context.Context, _ connectcli.Endpoint) (net.Conn, error) {
		var d net.Dialer
		addr := ln.Addr().String()
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil { // its listener is closed: the balancer has only the other one
			addr = s.gwSSH
			c, err = d.DialContext(ctx, "tcp", addr)
		}
		mu.Lock()
		defer mu.Unlock()
		dialed = append(dialed, addr)
		return c, err
	}})

	running := make(chan struct{})
	go func() { defer close(running); m.exec(t, "sleep 3") }()
	require.Eventually(t, func() bool {
		return s.count(t, "SELECT count(*) FROM session WHERE command = 'sleep 3' AND ended_at IS NULL") == 1
	}, 10*time.Second, 20*time.Millisecond)
	stop()
	require.Eventually(t, func() bool { // the front stops right after the drain began
		c, err := net.Dial("tcp", ln.Addr().String())
		if err == nil {
			_ = c.Close()
		}
		return err != nil
	}, 5*time.Second, 10*time.Millisecond)

	assert.Equal(t, "Linux\n", m.exec(t, "uname").Stdout)
	assert.Equal(t, "target\n", m.exec(t, "hostname").Stdout)
	mu.Lock()
	assert.Equal(t, []string{ln.Addr().String(), s.gwSSH}, dialed)
	mu.Unlock()
	for _, command := range []string{"uname", "hostname"} {
		assert.Equal(t, 1, s.count(t, "SELECT count(*) FROM session WHERE command = $1 AND agent_run_id IS NOT NULL", command))
	}
	<-running
	// By the session, not by the answer: a gateway that ends its drain may close
	// the connection before the exit status of the last command left it.
	require.Eventually(t, func() bool {
		return s.count(t, "SELECT count(*) FROM session WHERE command = 'sleep 3' AND end_reason = 'closed' AND exit_code = 0") == 1
	}, 10*time.Second, 50*time.Millisecond, "the command on the old connection ran to its end")
}
