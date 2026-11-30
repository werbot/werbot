package mcpremote

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/relay"
)

const wait = 5 * time.Second

// agentCtx is the ctx of a tool call of an agent run.
func agentCtx() context.Context {
	agent, run := uuid.New(), uuid.New()
	ctx := principal.With(context.Background(), principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), AgentID: &agent, RunID: &run})
	return mcpserver.WithToolCall(ctx, uuid.New())
}

// readAll reads stdout and stderr of res at once, then waits for its exit.
func readAll(res mcpserver.ExecResult) (stdout, stderr string, code int, err error) {
	var wg sync.WaitGroup
	var o, e []byte
	wg.Go(func() { o, _ = io.ReadAll(res.Stdout) })
	wg.Go(func() { e, _ = io.ReadAll(res.Stderr) })
	wg.Wait()
	code, err = res.Wait()
	return string(o), string(e), code, err
}

// Exec frames split in 7-byte chunks give the output and the exit code; a
// stream that ends without an exit frame is its close reason; Close closes
// the pipe "closed" once.
func TestRemoteBackendExec(t *testing.T) {
	p := execPipe("closed", stdout("Linux\n"), stderr("w"), exitCode(0))
	b := remoteBackend{d: newFakeDialer(func() *testPipe { return p })}
	res, err := b.Exec(agentCtx(), "web1", "uname")
	require.NoError(t, err)
	out, errOut, code, err := readAll(res)
	require.NoError(t, err)
	assert.Equal(t, "Linux\n", out)
	assert.Equal(t, "w", errOut)
	assert.Equal(t, 0, code)
	require.NoError(t, res.Close())
	require.NoError(t, res.Close())
	assert.Equal(t, []string{"closed"}, p.closeReasons())

	b = remoteBackend{d: newFakeDialer(func() *testPipe { return execPipe("closed", exitCode(3)) })}
	res, err = b.Exec(agentCtx(), "web1", "exit 3")
	require.NoError(t, err)
	_, _, code, err = readAll(res)
	require.NoError(t, err)
	assert.Equal(t, 3, code)

	b = remoteBackend{d: newFakeDialer(func() *testPipe { return execPipe("denied", stderr("Access denied\r\n")) })}
	res, err = b.Exec(agentCtx(), "web1", "rm -rf /")
	require.NoError(t, err)
	_, errOut, _, err = readAll(res)
	assert.Equal(t, "Access denied\r\n", errOut)
	require.EqualError(t, err, "stream closed: denied")

	d := newFakeDialer(func() *testPipe { return execPipe("closed", exitCode(0)) })
	person := principal.With(context.Background(), principal.Principal{UserID: uuid.New(), OrgID: uuid.New()})
	for _, ctx := range []context.Context{context.Background(), person} {
		_, err = remoteBackend{d: d}.Exec(ctx, "web1", "id")
		require.ErrorIs(t, err, errNoPrincipal, "no gateway call without the agent principal")
		_, err = remoteBackend{d: d}.Dial(ctx, "pg1")
		require.ErrorIs(t, err, errNoPrincipal)
	}
	assert.Empty(t, d.seen())
}

// Close of a command still running ends both outputs.
func TestRemoteBackendCloseEndsOutput(t *testing.T) {
	p := execPipe("", stdout("partial"))
	res, err := remoteBackend{d: newFakeDialer(func() *testPipe { return p })}.Exec(agentCtx(), "web1", "sleep 100")
	require.NoError(t, err)
	done := make(chan struct{})
	go func() { _, _, _, _ = readAll(res); close(done) }()
	require.NoError(t, res.Close())
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("outputs did not end after Close")
	}
}

// ssh_exec through the endpoint opens the exec as the recorded tool call and
// the run's agent, and answers its output.
func TestRemoteBackendToolCallID(t *testing.T) {
	s := newStand(t, func() *testPipe { return execPipe("closed", stdout("ok\n"), exitCode(0)) })
	res, err := s.client(t, "").CallTool(context.Background(), &mcp.CallToolParams{Name: "ssh_exec",
		Arguments: map[string]any{"resource": "web1", "command": "id"}})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	calls := s.dialer.seen()
	require.Len(t, calls, 1)
	require.NotNil(t, calls[0].toolCall)
	assert.Equal(t, s.api.callID, *calls[0].toolCall)
	assert.Equal(t, "web1", calls[0].resource)
	assert.Equal(t, "id", calls[0].command)
	assert.Equal(t, s.runs.run.RunID, *calls[0].p.RunID)
	assert.Equal(t, s.token.AgentID, *calls[0].p.AgentID)
	var out struct {
		Status, Stdout string
	}
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out))
	assert.Equal(t, "ok", out.Status)
	assert.Equal(t, "ok\n", out.Stdout)
}

// The client's token never reaches the gateway side: the Dialer gets only
// the principal and the ticket fields (resource, command, tool call), and
// neither holds it (Token has no field for the raw token either).
func TestRemoteBackendCarriesNoToken(t *testing.T) {
	s := newStand(t, func() *testPipe { return execPipe("closed", exitCode(0)) })
	_, err := s.client(t, "").CallTool(context.Background(), &mcp.CallToolParams{Name: "ssh_exec",
		Arguments: map[string]any{"resource": "web1", "command": "id"}})
	require.NoError(t, err)
	calls := s.dialer.seen()
	require.Len(t, calls, 1)
	c := calls[0]
	if strings.Contains(fmt.Sprintf("%#v %s %s %v", c.p, c.resource, c.command, c.toolCall), rawGood) {
		t.Fatal("the client token reached the Dialer")
	}
}

// A stream the gateway refuses makes db_query answer denied with the
// gateway's text, as on stdio, not a tool error.
func TestRemoteDBQueryDenied(t *testing.T) {
	s := newStand(t, nil)
	s.dialer.refuse = "denied"
	res, err := s.client(t, "").CallTool(context.Background(), &mcp.CallToolParams{Name: "db_query",
		Arguments: map[string]any{"resource": "pg1", "query": "select 1"}})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	var out struct{ Status, Message string }
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out))
	assert.Equal(t, "denied", out.Status)
	assert.Equal(t, "Access denied", out.Message)
}

// A client that goes away cancels its running ssh_exec, on 2026-07-28 and
// on older versions: the exec stream is closed long before the tool's
// timeout.
func TestToolCancelOnDisconnect(t *testing.T) {
	for _, version := range []string{ProtocolVersion, "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			p := execPipe("")
			s := newStand(t, func() *testPipe { return p })
			args := map[string]any{"resource": "web1", "command": "sleep 600"}
			c := newCall(9, "ssh_exec", args)
			if version != ProtocolVersion {
				c = call{header: map[string]string{"Mcp-Protocol-Version": version}, body: jsonString(map[string]any{
					"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": map[string]any{"name": "ssh_exec", "arguments": args}})}
			}
			ctx, cancel := context.WithCancel(context.Background())
			go func() { <-s.dialer.called; cancel() }()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.srv.URL, strings.NewReader(c.body))
			require.NoError(t, err)
			for k, v := range map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream",
				"Authorization": "Bearer " + rawGood} {
				req.Header.Set(k, v)
			}
			for k, v := range c.header {
				req.Header.Set(k, v)
			}
			if res, err := http.DefaultClient.Do(req); err == nil {
				_ = res.Body.Close()
				t.Fatalf("the request ended with %d before the cancel", res.StatusCode)
			}
			require.Eventually(t, func() bool { return len(p.closeReasons()) == 1 }, wait, 10*time.Millisecond, "the exec stream is closed")
		})
	}
}

// A stream the gateway ends "denied" or "not_connected" reads as its
// refusal text; another end stays the close error.
func TestRemoteBackendRefusals(t *testing.T) {
	for reason, want := range map[string]error{"denied": mcpserver.Refusal("Access denied"),
		"not_connected": mcpserver.Refusal("mcp upstream not connected"), "error": relay.CloseError{Reason: "error"}} {
		d := newFakeDialer(nil)
		d.refuse = reason
		c, err := remoteBackend{d: d}.Dial(agentCtx(), "jira")
		require.NoError(t, err)
		_, err = c.Read(make([]byte, 1))
		assert.Equal(t, want, err, reason)
	}
}
