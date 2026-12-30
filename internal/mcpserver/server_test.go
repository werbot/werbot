package mcpserver

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// TestAgentAPINarrow: the Connect clients of stdio satisfy the narrow interfaces.
func TestAgentAPINarrow(*testing.T) {
	var (
		_ ResourceLister = werbotv1connect.ResourceServiceClient(nil)
		_ RequestClient  = werbotv1connect.AccessRequestServiceClient(nil)
		_ AgentClient    = werbotv1connect.AgentServiceClient(nil)
	)
}

// srvAPI is a fake API with one ssh resource "srv" and one postgres "db".
func srvAPI(t *testing.T) *fakeAPI {
	a := newFakeAPI(t)
	a.resources = []*werbotv1.AccessibleResource{{Id: "id-srv", Name: "srv", Type: "ssh", Allowed: true},
		{Id: "id-db", Name: "db", Type: "postgres", Allowed: true}}
	return a
}

func TestNewServerToolsAndAnnotations(t *testing.T) {
	a := srvAPI(t)
	cs := connectServer(t, newFakeBackend(a, nil), ServerOptions{})
	assert.Equal(t, "werbot", cs.InitializeResult().ServerInfo.Name)
	res, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	type hints struct {
		readOnly    bool
		destructive *bool
	}
	got := map[string]hints{}
	for _, tl := range res.Tools {
		require.NotNil(t, tl.Annotations, tl.Name)
		got[tl.Name] = hints{tl.Annotations.ReadOnlyHint, tl.Annotations.DestructiveHint}
	}
	assert.Equal(t, map[string]hints{
		"list_resources": {readOnly: true},
		"ssh_exec":       {destructive: new(true)},
		"db_query":       {destructive: new(true)},
		"http_request":   {destructive: new(true)},
		"request_access": {destructive: new(false)},
		"run_status":     {readOnly: true},
		"propose_plan":   {destructive: new(false)},
	}, got)
}

func TestBeforeCallGatesTools(t *testing.T) {
	a := srvAPI(t)
	b := newFakeBackend(a, func() ExecResult { return doneExec("", "", 0) })
	cs := connectServer(t, b, ServerOptions{BeforeCall: func(ctx context.Context, _ RunRequest) (context.Context, error) {
		return WithRun(ctx, uuid.New()), errors.New("agent run is paused")
	}})
	for name, args := range map[string]map[string]any{
		"ssh_exec":     {"resource": "srv", "command": "id"},
		"db_query":     {"resource": "db", "query": "SELECT 1"},
		"http_request": siteArgs(nil),
	} {
		assert.Equal(t, "agent run is paused", errText(t, callTool(t, cs, name, args)))
	}
	assert.Empty(t, state(a, func() any { return a.toolCalls }), "RecordToolCall is not called")
	execs, dials := b.seen()
	assert.Empty(t, execs)
	assert.Empty(t, dials)
}

// The run comes only from BeforeCall: without one the tools that act as a
// run refuse and the backend is not called.
func TestToolsNeedRun(t *testing.T) {
	a := srvAPI(t)
	b := newFakeBackend(a, func() ExecResult { return doneExec("", "", 0) })
	cs := connectServer(t, b, ServerOptions{})
	for name, args := range map[string]map[string]any{
		"run_status":     {},
		"db_query":       {"resource": "db", "query": "SELECT 1"},
		"ssh_exec":       {"resource": "srv", "command": "id"},
		"http_request":   siteArgs(nil),
		"list_resources": {},
	} {
		assert.Equal(t, "agent run is not started", errText(t, callTool(t, cs, name, args)), name)
	}
	execs, dials := b.seen()
	assert.Empty(t, execs)
	assert.Empty(t, dials)
}

func TestToolCallInContext(t *testing.T) {
	a := srvAPI(t)
	run := uuid.New()
	b := newFakeBackend(a, func() ExecResult { return doneExec("Linux\n", "", 0) })
	cs := connectServer(t, b, ServerOptions{BeforeCall: withRun(run)})
	decode[ExecOutput](t, callTool(t, cs, "ssh_exec", map[string]any{"resource": "srv", "command": "uname"}))
	execs, _ := b.seen()
	require.Len(t, execs, 1)
	fin := finishes(a)
	require.Len(t, fin, 1)
	assert.Equal(t, execCall{resource: "srv", command: "uname", toolCall: uuid.MustParse(fin[0].id), run: run}, execs[0])
	assert.Equal(t, "ok", fin[0].status)
}

func TestSSHExecOverExecResult(t *testing.T) {
	call := func(t *testing.T, exec func() ExecResult) ExecOutput {
		cs := connectServer(t, newFakeBackend(srvAPI(t), exec), ServerOptions{BeforeCall: withRun(uuid.New())})
		return decode[ExecOutput](t, callTool(t, cs, "ssh_exec", map[string]any{"resource": "srv", "command": "x"}))
	}
	t.Run("ok", func(t *testing.T) {
		out := call(t, func() ExecResult { return doneExec("Linux\n", "", 0) })
		assert.Equal(t, ExecOutput{Status: "ok", ExitCode: new(0), Stdout: "Linux\n"}, out)
	})
	t.Run("denied", func(t *testing.T) {
		out := call(t, func() ExecResult { return doneExec("", "Command denied: no\r\n", 1) })
		assert.Equal(t, "denied", out.Status)
		assert.Equal(t, "Command denied: no", out.Message)
	})
	t.Run("truncated", func(t *testing.T) {
		out := call(t, func() ExecResult { return doneExec(strings.Repeat("o", 100000), strings.Repeat("e", 100000), 0) })
		assert.Equal(t, MaxOutput, len(out.Stdout)+len(out.Stderr))
		assert.True(t, out.Truncated)
	})
	t.Run("pending", func(t *testing.T) {
		a := pendingA1(srvAPI(t), "x")
		synctest.Test(t, func(t *testing.T) {
			e := newLiveExec()
			go func() {
				_, _ = e.errW.Write([]byte(waitNotice))
				time.Sleep(dbquery.PendingAfter) // the gateway refuses at its hold deadline
				_, _ = e.errW.Write([]byte(retryText))
				e.exit(1)
			}()
			start := time.Now()
			cs := connectServer(t, newFakeBackend(a, func() ExecResult { return e.res }), ServerOptions{BeforeCall: withRun(uuid.New())})
			out := decode[ExecOutput](t, callTool(t, cs, "ssh_exec", map[string]any{"resource": "srv", "command": "x"}))
			assert.Equal(t, dbquery.PendingAfter, time.Since(start), "pending_approval on the gateway's refusal")
			assert.Equal(t, ExecOutput{Status: "pending_approval", ApprovalID: "a1", ApprovalURL: "https://werbot.test/requests?id=a1",
				Message: "waiting for an approval; call ssh_exec again with the same resource and command once it is approved"}, out)
			assert.Equal(t, int32(1), e.closes.Load(), "Close exactly once")
		})
	})
}

// After the gateway's Approved line the call waits for the command past
// PendingAfter; its own exit code or a refusal after the approval is the
// result (G17).
func TestSSHExecApprovedLine(t *testing.T) {
	const notice = "Waiting for approval a1, timeout 5m\r\nhttps://werbot.test/requests?id=a1\r\n"
	for _, tc := range []struct {
		name, after string
		code        int
		status, msg string
	}{
		{"exit code", "", 4, "ok", ""},
		{"refused after the approval", "Agent limit exceeded\r\n", 1, "error", "Agent limit exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := srvAPI(t)
			synctest.Test(t, func(t *testing.T) {
				e := newLiveExec()
				go func() {
					_, _ = e.errW.Write([]byte(notice))
					time.Sleep(dbquery.PendingAfter / 2)
					_, _ = e.errW.Write([]byte("Approved\r\n"))
					time.Sleep(3 * dbquery.PendingAfter) // the approved command prints nothing for a while
					_, _ = e.errW.Write([]byte(tc.after))
					e.exit(tc.code)
				}()
				cs := connectServer(t, newFakeBackend(a, func() ExecResult { return e.res }), ServerOptions{BeforeCall: withRun(uuid.New())})
				out := decode[ExecOutput](t, callTool(t, cs, "ssh_exec", map[string]any{"resource": "srv", "command": "touch f", "timeout": 600}))
				assert.Equal(t, ExecOutput{Status: tc.status, Message: tc.msg, ExitCode: new(tc.code), Stderr: notice + "Approved\r\n" + tc.after,
					ApprovalID: "a1", ApprovalURL: "https://werbot.test/requests?id=a1"}, out)
			})
		})
	}
}

// One server keeps the resource list of each run apart: a run never sees
// nor runs on the resources of another (R10).
func TestResourceCachePerRun(t *testing.T) {
	runA, runB := uuid.New(), uuid.New()
	b := newFakeBackend(srvAPI(t), func() ExecResult { return doneExec("", "", 0) })
	b.api.Resources = perRunLister{
		runA: {{Id: "id-srv", Name: "srv", Type: "ssh", Allowed: true}},
		runB: {{Id: "id-db", Name: "db", Type: "postgres", Allowed: true}},
	}
	var current atomic.Pointer[uuid.UUID]
	current.Store(&runA)
	cs := connectServer(t, b, ServerOptions{BeforeCall: func(ctx context.Context, _ RunRequest) (context.Context, error) {
		return WithRun(ctx, *current.Load()), nil
	}})
	names := func() []string {
		var out []string
		for _, r := range decode[resourcesOutput](t, callTool(t, cs, "list_resources", map[string]any{})).Resources {
			out = append(out, r.Name)
		}
		return out
	}
	assert.Equal(t, []string{"srv"}, names())
	current.Store(&runB)
	assert.Equal(t, []string{"db"}, names(), "run B sees only its own list")
	assert.Equal(t, "resource srv not found", errText(t, callTool(t, cs, "ssh_exec", map[string]any{"resource": "srv", "command": "id"})))
	execs, _ := b.seen()
	assert.Empty(t, execs, "no exec on a resource of another run")
}

// perRunLister answers the resource list of the run of ctx.
type perRunLister map[uuid.UUID][]*werbotv1.AccessibleResource

func (l perRunLister) ListAccessibleResources(ctx context.Context, _ *connect.Request[werbotv1.ListAccessibleResourcesRequest]) (*connect.Response[werbotv1.ListAccessibleResourcesResponse], error) {
	run, _ := RunFrom(ctx)
	return connect.NewResponse(&werbotv1.ListAccessibleResourcesResponse{Resources: l[run]}), nil
}

func TestDBQueryUsesWarmPool(t *testing.T) {
	a := srvAPI(t)
	b := newFakeBackend(a, nil)
	runs := []uuid.UUID{uuid.New(), uuid.New()}
	var current int
	cs := connectServer(t, b, ServerOptions{BeforeCall: func(ctx context.Context, _ RunRequest) (context.Context, error) {
		return WithRun(ctx, runs[current]), nil
	}})
	query := func() string {
		return decode[dbquery.Result](t, callTool(t, cs, "db_query", map[string]any{"resource": "db", "query": "SELECT 1"})).Status
	}
	assert.Equal(t, "ok", query())
	assert.Equal(t, "ok", query())
	_, dials := b.seen()
	assert.Equal(t, []string{"db"}, dials, "one warm stream per run")
	current = 1
	assert.Equal(t, "ok", query())
	_, dials = b.seen()
	assert.Equal(t, []string{"db", "db"}, dials, "another run opens its own stream")
}

func TestOverheadObserved(t *testing.T) {
	reg := metrics.NewRegistry()
	h := reg.Histogram("werbot_test_overhead_seconds", "test", []float64{0.001})
	cs := connectServer(t, newFakeBackend(srvAPI(t), nil), ServerOptions{BeforeCall: withRun(uuid.New()), Overhead: h})
	decode[resourcesOutput](t, callTool(t, cs, "list_resources", map[string]any{}))
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	assert.Contains(t, rec.Body.String(), "werbot_test_overhead_seconds_count 1")
}
