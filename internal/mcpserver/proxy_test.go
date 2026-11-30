package mcpserver

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// listTools is the tools/list answer of cs by name.
func listTools(t *testing.T, cs *mcp.ClientSession) map[string]*mcp.Tool {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	out := map[string]*mcp.Tool{}
	for _, tl := range res.Tools {
		out[tl.Name] = tl
	}
	return out
}

// tools/list shows the server's tools and the proxy tools of the run as
// "<resource>__<tool>" with the pinned description and schema, read-only
// only for the class read; the list is cached per run for ProxyToolsTTL.
func TestMCPServerListsProxyTools(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &fakeAPI{proxyTools: []*werbotv1.ProxyTool{
			{Resource: "jira", Name: "get_issue", Description: "Read an issue",
				InputSchemaJson: `{"type":"object","properties":{"key":{"type":"string"}}}`, Classes: []string{"read"}},
			{Resource: "jira", Name: "delete_issue", Description: "Delete an issue", InputSchemaJson: `{"type":"object"}`,
				Classes: []string{"opaque"}, RequiresApproval: true}}}
		cs := connectServer(t, newFakeBackend(a, nil), ServerOptions{BeforeCall: withRun(uuid.New())})
		lists := func() int { return state(a, func() int { return a.proxyLists }) }

		tools := listTools(t, cs)
		assert.Contains(t, tools, "list_resources", "the server's own tools stay")
		get, del := tools["jira__get_issue"], tools["jira__delete_issue"]
		require.NotNil(t, get)
		require.NotNil(t, del)
		assert.Equal(t, "Read an issue", get.Description)
		assert.Equal(t, map[string]any{"type": "object", "properties": map[string]any{"key": map[string]any{"type": "string"}}}, get.InputSchema)
		assert.Equal(t, &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: new(false)}, get.Annotations)
		assert.Equal(t, "Delete an issue", del.Description)
		assert.Equal(t, &mcp.ToolAnnotations{DestructiveHint: new(true)}, del.Annotations)

		listTools(t, cs)
		assert.Equal(t, 1, lists(), "a second list within ProxyToolsTTL is cached")
		time.Sleep(ProxyToolsTTL)
		listTools(t, cs)
		assert.Equal(t, 2, lists(), "an expired list is asked again")
	})
}

// proxyRig is the server over a proxyBackend to the upstream with the jira
// tools echo, approve and deny; its warm pool closes with the test.
func proxyRig(t *testing.T, opts ServerOptions) (*fakeAPI, proxyBackend, *mcp.ClientSession) {
	t.Helper()
	a := &fakeAPI{proxyTools: jiraTools("echo", "approve", "deny")}
	b := proxyBackend{newFakeBackend(a, nil), newUpstream(t)}
	opts.Warm = NewWarmPool(b.Dial, WarmIdle)
	t.Cleanup(func() { _ = opts.Warm.Close() })
	return a, b, connectServer(t, b, opts)
}

// A proxy call reaches the upstream tool over one warm gateway stream of
// the run and answers its result as it is; it is recorded under its full
// name with masked arguments and finished with the status of the answer.
func TestMCPServerProxyCall(t *testing.T) {
	reg := metrics.NewRegistry()
	h := reg.Histogram("werbot_test_proxy_overhead_seconds", "test", []float64{0.001})
	a, b, cs := proxyRig(t, ServerOptions{BeforeCall: withRun(uuid.New()), Overhead: h})

	res := callTool(t, cs, "jira__echo", map[string]any{"text": "hi", "token": "s3cret"})
	require.False(t, res.IsError, "%v", res.Content)
	assert.Equal(t, []mcp.Content{&mcp.TextContent{Text: "echo: hi"}}, res.Content)
	res = callTool(t, cs, "jira__echo", map[string]any{"text": "again"})
	assert.Equal(t, []mcp.Content{&mcp.TextContent{Text: "echo: again"}}, res.Content)
	res = callTool(t, cs, "jira__approve", map[string]any{})
	assert.True(t, res.IsError)
	assert.Contains(t, errText(t, res), "werbot: approval required a1")
	res = callTool(t, cs, "jira__deny", map[string]any{})
	assert.Equal(t, "werbot: tool call denied: not allowed (opaque)", errText(t, res))

	_, dials := b.seen()
	assert.Equal(t, []string{"jira"}, dials, "one gateway stream per run and resource")
	calls := state(a, func() []*werbotv1.RecordToolCallRequest { return a.toolCalls })
	require.Len(t, calls, 4)
	assert.Equal(t, map[string]any{"text": "hi", "token": "[masked]"}, calls[0].GetArguments().AsMap())
	var names, statuses []string
	for i, c := range calls {
		names = append(names, c.GetTool())
		statuses = append(statuses, finishes(a)[i].status)
	}
	assert.Equal(t, []string{"jira__echo", "jira__echo", "jira__approve", "jira__deny"}, names)
	assert.Equal(t, []string{"ok", "ok", "pending_approval", "denied"}, statuses)
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	assert.Contains(t, rec.Body.String(), "werbot_test_proxy_overhead_seconds_count 4")

	res = callTool(t, cs, "jira__nope", map[string]any{})
	assert.Equal(t, "werbot: tool jira__nope is not available", errText(t, res))
	assert.Equal(t, 2, state(a, func() int { return a.proxyLists }), "a miss asks for the list once more")
	assert.Len(t, state(a, func() []*werbotv1.RecordToolCallRequest { return a.toolCalls }), 4, "an unknown tool is not recorded")
}

// The proxy client never opens the standalone GET stream (an agent's GET is
// refused).
func TestProxyClientNoStandaloneSSE(t *testing.T) {
	_, b, cs := proxyRig(t, ServerOptions{BeforeCall: withRun(uuid.New())})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second) // a GET stream would hold the one connection
	defer cancel()
	for range 2 {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "jira__echo", Arguments: map[string]any{"text": "hi"}})
		require.NoError(t, err)
		require.False(t, res.IsError, "%v", res.Content)
	}
	assert.Zero(t, b.up.gets.Load())
}

// A call that ends with its caller (cancel or deadline) leaves the warm
// session of the run in place.
func TestProxyCallCanceledKeepsSession(t *testing.T) {
	a := &fakeAPI{}
	b := proxyBackend{newFakeBackend(a, nil), newUpstream(t)}
	w := NewWarmPool(b.Dial, WarmIdle)
	t.Cleanup(func() { _ = w.Close() })
	s := newServer(b, ServerOptions{Warm: w}, newResourceCache())
	run := uuid.New()
	ctx := WithRun(t.Context(), run)
	session := func() *mcp.ClientSession {
		w.mu.Lock()
		e := w.runs[run]
		w.mu.Unlock()
		e.opening.Lock()
		defer e.opening.Unlock()
		return e.sessions["jira"]
	}

	_, _, err := s.callUpstream(ctx, proxyTarget{"jira", "echo"}, nil)
	require.NoError(t, err)
	warm := session()
	require.NotNil(t, warm)
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, _, err = s.callUpstream(short, proxyTarget{"jira", "wait"}, nil)
	require.Error(t, err)
	assert.Same(t, warm, session(), "the caller's deadline is not a broken session")
	res, _, err := s.callUpstream(ctx, proxyTarget{"jira", "echo"}, []byte(`{"text":"after"}`))
	require.NoError(t, err)
	assert.Equal(t, []mcp.Content{&mcp.TextContent{Text: "echo: after"}}, res.Content)
}

// A session the gateway refuses to open is a tool error with its refusal
// text, not a JSON-RPC error; it finishes denied when the policy refused it
// (as db_query), else error.
func TestProxyCallRefusedSession(t *testing.T) {
	for text, status := range map[Refusal]string{"Access denied": "denied", "mcp upstream not connected": "error"} {
		a := &fakeAPI{}
		a.proxyTools = jiraTools("echo")
		b := refusingBackend{newFakeBackend(a, nil), text}
		w := NewWarmPool(b.Dial, WarmIdle)
		t.Cleanup(func() { _ = w.Close() })
		cs := connectServer(t, b, ServerOptions{Warm: w, BeforeCall: withRun(uuid.New())})
		res := callTool(t, cs, "jira__echo", map[string]any{"text": "hi"})
		assert.Equal(t, string(text), errText(t, res))
		assert.Equal(t, status, finishes(a)[0].status, text)
	}
}

// A proxy call runs BeforeCall first: its refusal is the tool error and
// nothing is listed, recorded or dialed; a list without a run shows the
// server's tools alone.
func TestProxyCallRunsBeforeCall(t *testing.T) {
	a, b, cs := proxyRig(t, ServerOptions{BeforeCall: func(context.Context, RunRequest) (context.Context, error) {
		return nil, errors.New("run is paused")
	}})
	res := callTool(t, cs, "jira__echo", map[string]any{"text": "hi"})
	assert.Equal(t, "run is paused", errText(t, res))
	tools := listTools(t, cs)
	assert.Contains(t, tools, "list_resources")
	assert.NotContains(t, tools, "jira__echo")
	_, dials := b.seen()
	assert.Empty(t, dials)
	assert.Zero(t, state(a, func() int { return a.proxyLists }))
	assert.Empty(t, state(a, func() []*werbotv1.RecordToolCallRequest { return a.toolCalls }))
}

// stdio: tools/list starts the run (Owner O1) and lists its proxy tools.
func TestProxyListStartsRun(t *testing.T) {
	a := newFakeAPI(t)
	a.set(func() { a.proxyTools = jiraTools("echo") })
	h := startRun(t, Options{Profile: a.profile()})
	tools := listTools(t, h.sdk(t))
	assert.Contains(t, tools, "jira__echo")
	forms := a.forms()
	require.Len(t, forms, 1)
	assert.Equal(t, "claude-code", forms[0].Get("werbot_client"))
}

// One MCP session per run and resource while the run uses it; it closes
// with the run's idle timer, or at once when its call broke it.
func TestWarmPoolSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		up := mcp.NewServer(&mcp.Implementation{Name: "up"}, nil)
		opens := 0
		open := func(ctx context.Context) (*mcp.ClientSession, error) {
			opens++
			ct, st := mcp.NewInMemoryTransports()
			if _, err := up.Connect(ctx, st, nil); err != nil {
				return nil, err
			}
			return mcp.NewClient(&mcp.Implementation{Name: "werbot"}, nil).Connect(ctx, ct, nil)
		}
		w, run, ctx := NewWarmPool(nil, WarmIdle), uuid.New(), t.Context()
		session := func(resource string) (*mcp.ClientSession, func(bool)) {
			cs, release, err := w.Session(ctx, run, resource, open)
			require.NoError(t, err)
			return cs, release
		}
		jira, rel1 := session("jira")
		again, rel2 := session("jira")
		_, rel3 := session("wiki")
		assert.Same(t, jira, again)
		assert.Equal(t, 2, opens, "one per resource")
		rel1(false)
		rel2(false)
		rel3(false)
		closed := make(chan struct{})
		go func() { _ = jira.Wait(); close(closed) }()
		time.Sleep(WarmIdle - time.Second)
		synctest.Wait()
		require.Equal(t, 1, w.size(), "still warm")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		assert.Zero(t, w.size())
		<-closed

		broken, release := session("jira")
		release(true)
		fresh, release := session("jira")
		assert.NotSame(t, broken, fresh, "a broken session is replaced")
		assert.Equal(t, 4, opens)
		release(false)
		require.NoError(t, w.Close())
		_, _, err := w.Session(ctx, run, "jira", open)
		assert.ErrorIs(t, err, errWarmClosed)
	})
}
