//go:build cluster

package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// Resources and queries of the phase-3 multi-node scenarios (13 §14, §17)
// on the targets of SetupPhase3 (test/targets/*.sql: orders 1..3).
const (
	prodDB, prodMySQL, prodRedis = "prod-db", "prod-mysql", "prod-redis"
	selectOrders                 = "SELECT id FROM orders ORDER BY id"
	updateFirst                  = "UPDATE orders SET qty = qty + 1 WHERE id = 1"
	updateSecond                 = "UPDATE orders SET qty = qty + 1 WHERE id = 2"
	// affinityCalls are enough calls of one token through the API front
	// that round robin would spread them over both replicas.
	affinityCalls = 6
	planTTL       = 5 * time.Minute
	// readyTries reads of a new run, readyEvery apart, wait for a gateway
	// snapshot that carries the verified agent credential; they stay below
	// the 5 refusals in a row that pause a run (contract §3.4).
	readyTries = 4
	readyEvery = 3 * time.Second
	// parserWarm bounds the lazy warm-up of a server's SQL parser
	// (libpg_query in WebAssembly, docs/scaling.md): the compile and the
	// instance pool take seconds; until then every text is opaque.
	parserWarm = time.Minute
)

// TestScenario21RemoteMCPAcrossReplicas (13 §14 multi-node 21): through
// the API front the calls of one token stay on one replica (nginx hash on
// Authorization), so its warm database session is reused; with the pool's
// only tunnel on server2, remote MCP on server1 still runs ssh_exec and
// db_query on gw2, recorded by the server (preflight 26: C33).
func TestScenario21RemoteMCPAcrossReplicas(t *testing.T) {
	st.Healthy(t)
	p := st.SetupPhase3(t)
	t.Cleanup(func() { st.Healthy(t) })
	ctx := context.Background()

	since := dbNow(t)
	edge := remoteOn(t, st.Edge, st.MCPToken(t))
	requireAgentReady(t, edge)
	for range affinityCalls {
		res := prodQuery(t, edge, "SELECT 1")
		require.Equal(t, "ok", res.Status, res.Message)
	}
	assert.Len(t, runInstances(t, remoteRun(t, since), p.Resources[prodDB]), 1, "one warm session: the token stays on one replica")

	_, err := st.Compose(ctx, "stop", "gw1")
	require.NoError(t, err)
	require.NoError(t, poll(ctx, onlineWindow+15*time.Second, func(ctx context.Context) error {
		got, err := onlineInstances(ctx)
		if err == nil && !slices.Equal(got, []string{"gw2"}) {
			err = fmt.Errorf("online instances %v, want [gw2]", got)
		}
		if err == nil {
			err = streamsOn(ctx, 0, 1)
		}
		return err
	}), "the pool's only tunnel is gw2 -> server2")

	since = dbNow(t)
	a := remoteOn(t, st.A, st.MCPToken(t)) // server1: no tunnel of the pool
	out := remoteCall[mcpserver.ExecOutput](t, a, "ssh_exec", map[string]any{"resource": "target", "command": "hostname"})
	require.Equal(t, "ok", out.Status, out.Message)
	assert.Equal(t, "target\n", out.Stdout)
	res := prodQuery(t, a, selectOrders)
	require.Equal(t, "ok", res.Status, res.Message)
	assert.Equal(t, [][]any{{"1"}, {"2"}, {"3"}}, res.Rows)

	run := remoteRun(t, since)
	assert.Equal(t, []string{"gw2"}, runInstances(t, run, st.Resources["target"]), "ssh_exec ran on gw2")
	assert.Equal(t, []string{"gw2"}, runInstances(t, run, p.Resources[prodDB]), "db_query ran on gw2")
	assert.Equal(t, map[string]string{"ssh_exec": "ok server", "db_query": "ok server"}, toolCallsOf(t, run))
}

// TestScenario24PlanApprovalAcrossReplicas (13 §14 multi-node 24): a plan
// proposed through server1 and approved by bob on server2 lets its steps run
// at once through either replica, within ApprovalPropagation, without a
// command approval.
func TestScenario24PlanApprovalAcrossReplicas(t *testing.T) {
	st.Healthy(t)
	p := st.SetupPhase3(t)
	bob := approverOn(t, st.B) // the sponsor may not approve while bob may
	ctx := context.Background()
	tok := st.MCPToken(t) // one client session: one run on both replicas
	a, b := remoteOn(t, st.A, tok), remoteOn(t, st.B, tok)
	requireAgentReady(t, a)
	requireAgentReady(t, b)                               // the other gateway's snapshot may lag
	warmParser(t, st.A, p.Resources[prodDB], updateFirst) // server1 decides the plan
	qty := sumQty(t, a)
	steps := []map[string]any{{"resource": prodDB, "query": updateFirst}, {"resource": prodDB, "query": updateSecond}}
	plan := remoteCall[struct {
		Status     string
		ApprovalID string `json:"approval_id"`
		Steps      []struct {
			Classes  []string
			Decision string
		}
	}](t, a, "propose_plan", map[string]any{"reason": "cluster plan", "ttl": planTTL.String(), "steps": steps})
	require.Len(t, plan.Steps, 2)
	for i, s := range plan.Steps {
		require.Equal(t, "approval", s.Decision, "step %d, classes %v", i, s.Classes)
	}
	require.Equal(t, "pending_approval", plan.Status)
	var kind string
	var run uuid.UUID
	require.NoError(t, st.DB.QueryRow(ctx, "SELECT kind, agent_run_id FROM approval WHERE id = $1", plan.ApprovalID).Scan(&kind, &run))
	require.Equal(t, "plan", kind)

	t0 := time.Now()
	_, err := bob.AccessRequests.Approve(ctx, connect.NewRequest(&werbotv1.ApproveRequest{Id: plan.ApprovalID}))
	require.NoError(t, err)
	for _, step := range []struct {
		r          *p3stand.RemoteMCP
		via, query string
	}{{a, "server1", updateFirst}, {b, "server2", updateSecond}} {
		res := prodQuery(t, step.r, step.query)
		require.Equal(t, "ok", res.Status, "planned step through %s: %s", step.via, res.Message)
		require.LessOrEqual(t, time.Since(t0), ApprovalPropagation, "planned step through %s runs without a new approval", step.via)
		t0 = time.Now()
	}
	var commands int
	require.NoError(t, st.DB.QueryRow(ctx, "SELECT count(*) FROM approval WHERE kind = 'command' AND agent_run_id = $1", run).Scan(&commands))
	assert.Zero(t, commands, "the plan approved the steps, no command approval")
	assert.Equal(t, qty+2, sumQty(t, b), "both planned writes ran once")
}

// remoteOn connects a remote MCP client to /mcp of api with token; Cleanup closes it.
func remoteOn(t *testing.T, api API, token string) *p3stand.RemoteMCP {
	t.Helper()
	r, err := p3stand.DialMCP(t.Context(), api.BaseURL, token)
	require.NoError(t, err, "connect to %s/mcp", api.BaseURL)
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// remoteCall calls tool with args as r and decodes its structured result; a
// tool error fails the test.
func remoteCall[T any](t *testing.T, r *p3stand.RemoteMCP, tool string, args map[string]any) T {
	t.Helper()
	res, err := r.Call(t.Context(), tool, args)
	require.NoError(t, err, tool)
	require.False(t, res.IsError, "%s is a tool error: %s", tool, ToolText(res))
	var out T
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// prodQuery runs db_query of text on prod-db as r.
func prodQuery(t *testing.T, r *p3stand.RemoteMCP, text string) dbquery.Result {
	t.Helper()
	return remoteCall[dbquery.Result](t, r, "db_query", map[string]any{"resource": prodDB, "query": text})
}

// requireAgentReady requires a read of prod-db as r to answer ok within
// readyTries: the positive control before the scenario (preflight 26: G3).
func requireAgentReady(t *testing.T, r *p3stand.RemoteMCP) {
	t.Helper()
	var last dbquery.Result
	for range readyTries {
		if last = prodQuery(t, r, "SELECT 1"); last.Status == "ok" {
			return
		}
		time.Sleep(readyEvery)
	}
	t.Fatalf("health check of %s: %s %s", prodDB, last.Status, last.Message)
}

// warmParser waits until the SQL parser of the replica behind api calls
// text on resource a write. A server warms libpg_query on its first SQL
// classification and calls every text opaque until it is ready
// (docs/scaling.md), so a plan proposed on a cold or restarted replica
// denies its writes instead of asking an approval for them.
func warmParser(t *testing.T, api API, resource uuid.UUID, text string) {
	t.Helper()
	req := &werbotv1.TestCommandRequest{Subject: &werbotv1.TestCommandRequest_UserId{UserId: st.AliceID.String()},
		ResourceId: resource.String(), Command: text}
	require.NoError(t, poll(t.Context(), parserWarm, func(ctx context.Context) error {
		res, err := api.Policy.TestCommand(ctx, connect.NewRequest(req))
		if err != nil {
			return err
		}
		if c := res.Msg.GetClasses(); !slices.Equal(c, []string{"write"}) {
			return fmt.Errorf("classes %v", c)
		}
		return nil
	}), "SQL parser of %s", api.BaseURL)
}

// sumQty is the sum of the order quantities of prod-db, read as r.
func sumQty(t *testing.T, r *p3stand.RemoteMCP) int {
	t.Helper()
	res := prodQuery(t, r, "SELECT sum(qty) FROM orders")
	require.Len(t, res.Rows, 1)
	n, err := strconv.Atoi(fmt.Sprint(res.Rows[0][0]))
	require.NoError(t, err)
	return n
}

// remoteRun is the run a remote MCP client started at or after since; the
// scenarios start one run at a time.
func remoteRun(t *testing.T, since time.Time) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT id FROM agent_run WHERE started_at >= $1
		ORDER BY started_at DESC LIMIT 1`, since).Scan(&id), "run since %s", since)
	return id
}

// runInstances are the gateway instances of the sessions of run on resource, oldest first.
func runInstances(t *testing.T, run, resource uuid.UUID) []string {
	t.Helper()
	rows, err := st.DB.Query(context.Background(), `SELECT coalesce(gi.hostname, '') FROM session s
		LEFT JOIN gateway_instance gi ON gi.id = s.gateway_instance_id
		WHERE s.agent_run_id = $1 AND s.resource_id = $2 ORDER BY s.started_at, s.id`, run, resource)
	require.NoError(t, err)
	hosts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return hosts
}

// toolCallsOf maps each tool called in run to "<status> <source>" of its last
// call, once every call has finished.
func toolCallsOf(t *testing.T, run uuid.UUID) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, poll(context.Background(), approvalAppears, func(ctx context.Context) error {
		rows, err := st.DB.Query(ctx, `SELECT tool, status || ' ' || source FROM agent_tool_call
			WHERE run_id = $1 ORDER BY started_at`, run)
		if err != nil {
			return err
		}
		calls, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Tool, State string }])
		if err != nil {
			return err
		}
		clear(out)
		for _, c := range calls {
			if out[c.Tool] = c.State; c.State == "running server" {
				return fmt.Errorf("%s still running", c.Tool)
			}
		}
		return nil
	}))
	return out
}

// streamsOn requires werbot_tunnel_streams of server1 and server2 to be s1 and s2.
func streamsOn(ctx context.Context, s1, s2 int64) error {
	for svc, want := range map[string]int64{"server1": s1, "server2": s2} {
		addr, err := st.port(ctx, svc, 9100)
		if err != nil {
			return err
		}
		if got, err := ReadMetric(addr, "werbot_tunnel_streams"); err != nil || got != want {
			return fmt.Errorf("werbot_tunnel_streams %s = %d (%v), want %d", svc, got, err, want)
		}
	}
	return nil
}

// dbNow is the stand's clock (Postgres): session and run times are stamped on it.
func dbNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, st.DB.QueryRow(context.Background(), "SELECT now()").Scan(&now))
	return now
}
