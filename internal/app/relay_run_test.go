package app

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// The token of a run that may not act opens no relay: each run opens one,
// then stops, and is refused before the relay counts the open, looks up a
// pool or issues a ticket.
func TestRelayRefusesInactiveRun(t *testing.T) {
	s := startStack(t)
	_, cli := s.cliLogin(t, false)
	ctx, agents, pool := t.Context(), s.agentsAPI(t), s.gatewayID.String()
	locks := signIn(t, s.url, "alice@example.com").locks
	tickets := func() int { return s.count(t, "SELECT count(*) FROM stream_ticket") }
	opens := func() int {
		return s.count(t, "SELECT coalesce(sum(count), 0)::int FROM rate_limit WHERE key LIKE 'relay:%'")
	}

	stops := map[string]struct {
		body string
		stop func(run *clientauth.AgentProfile) error
	}{
		"live": {},
		"ended": {"agent run is not active", func(run *clientauth.AgentProfile) error {
			_, err := agents.EndRun(ctx, connect.NewRequest(&werbotv1.EndRunRequest{Id: run.RunID.String()}))
			return err
		}},
		"frozen": {"agent is frozen", func(run *clientauth.AgentProfile) error {
			_, err := agents.UpdateAgent(ctx, connect.NewRequest(&werbotv1.UpdateAgentRequest{Id: run.AgentID.String(), Status: "frozen"}))
			return err
		}},
		"locked": {"agent is locked", func(run *clientauth.AgentProfile) error {
			_, err := locks.CreateLock(ctx, connect.NewRequest(&werbotv1.CreateLockRequest{TargetType: "agent_run", TargetId: run.RunID.String(), Reason: "test"}))
			return err
		}},
		"paused": {"agent run is not active", func(run *clientauth.AgentProfile) error {
			_, err := s.sys.Exec(ctx, "UPDATE agent_run SET status = 'paused' WHERE id = $1", run.RunID)
			return err
		}},
	}
	for name, c := range stops {
		t.Run(name, func(t *testing.T) {
			run, err := cli.ExchangeAgent(ctx, name, "test", "")
			require.NoError(t, err)
			_, status, body := relayOpen(t, run.HTTPClient(), s.url, pool, "")
			require.Equal(t, http.StatusSwitchingProtocols, status, "a live run: %s", body)
			if c.stop == nil {
				return
			}
			require.NoError(t, c.stop(run))
			issued, counted := tickets(), opens()
			for _, id := range []string{pool, uuid.NewString()} {
				_, status, body = relayOpen(t, run.HTTPClient(), s.url, id, "")
				assert.Equal(t, http.StatusForbidden, status)
				assert.True(t, strings.HasPrefix(body, c.body), body) // werbot agent run looks for the start
			}
			assert.Equal(t, issued, tickets(), "no ticket")
			assert.Equal(t, counted, opens(), "the relay, which counts an open before it takes a slot, is not reached")
		})
	}
	_, status, _ := relayOpen(t, cli.HTTPClient(), s.url, pool, "")
	assert.Equal(t, http.StatusSwitchingProtocols, status, "the sponsor goes on")
}

// A run that cannot be checked is not let through; a person needs no check.
func TestRelayRunCheckFails(t *testing.T) {
	pool, _ := dbtest.New(t)
	agents := agentic.New(pool, &dbtest.Mails{}, agentic.Config{})
	pool.Close()
	var logs bytes.Buffer
	reached := 0
	h := liveRuns(agents, slog.New(slog.NewTextHandler(&logs, nil)), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	get := func(p principal.Principal) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/ssh/x", nil).WithContext(principal.With(t.Context(), p)))
		return rec
	}
	person := principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), AuthMethod: principal.AuthMethodOAuth}
	get(person)
	require.Equal(t, 1, reached)

	run, id := person, uuid.New()
	run.AgentID, run.RunID = &id, &id
	rec := get(run)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "try again later\n", rec.Body.String(), "the cause stays in the log")
	assert.Contains(t, logs.String(), "closed pool")
	run.RunID = nil
	assert.Equal(t, http.StatusForbidden, get(run).Code, "an agent without a run")
	assert.Equal(t, 1, reached)
}

// relaySSH logs in to user over the relay of the stack's pool with the token
// of hc and the SSH key signer.
func (s *stack) relaySSH(t *testing.T, hc *http.Client, user string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.url, "http")+"/v1/ssh/"+s.gatewayID.String(), //nolint:bodyclose // websocket.Dial owns the body
		&websocket.DialOptions{HTTPClient: hc})
	require.NoError(t, err)
	conn, chans, reqs, err := gossh.NewClientConn(websocket.NetConn(ctx, ws, websocket.MessageBinary), "relay", &gossh.ClientConfig{User: user,
		Auth: []gossh.AuthMethod{gossh.PublicKeys(signer)}, HostKeyCallback: func(string, net.Addr, gossh.PublicKey) error { return nil }})
	require.NoError(t, err)
	c := gossh.NewClient(conn, chans, reqs)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// An SSH session of a run that is already open over the relay ends with the
// run, and the connection opens no other one: the gateway sees to it, as for
// a session over its own address.
func TestRelaySessionEndsWithRun(t *testing.T) {
	s, _, p := agentStack(t)
	s.classRule(t, "sleep", "read")
	run, err := p.ExchangeAgent(t.Context(), "e2e", "test", "")
	require.NoError(t, err)
	signer, err := run.Signer(t.Context())
	require.NoError(t, err)
	c := s.relaySSH(t, run.HTTPClient(), "alice+srv", signer)
	require.Eventually(t, func() bool {
		return exec1(c, "uname") == nil
	}, settle, 200*time.Millisecond, "the run's agent and rules reached the gateway")

	done := make(chan error, 1)
	go func() { done <- exec1(c, "sleep 30") }()
	open := "SELECT count(*) FROM session WHERE agent_run_id = $1 AND command = 'sleep 30' AND transport = 'relay' AND ended_at IS NULL"
	require.Eventually(t, func() bool { return s.count(t, open, run.RunID) == 1 }, settle, 50*time.Millisecond)

	_, err = s.agentsAPI(t).EndRun(t.Context(), connect.NewRequest(&werbotv1.EndRunRequest{Id: run.RunID.String()}))
	require.NoError(t, err)
	select {
	case err := <-done:
		require.Error(t, err, "the command did not succeed")
	case <-time.After(5 * time.Second):
		t.Fatal("the session outlives its run")
	}
	assert.Error(t, exec1(c, "uname"), "no other session on the same connection")
}

// exec1 runs cmd in a session of its own on c.
func exec1(c *gossh.Client, cmd string) error {
	ss, err := c.NewSession()
	if err != nil {
		return err
	}
	defer func() { _ = ss.Close() }()
	return ss.Run(cmd)
}
