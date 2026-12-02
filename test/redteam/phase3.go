//go:build redteam

package redteam

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// Database targets of the phase-3 stand (test/targets/phase3.yaml) and the
// bounds of their scenarios (13 §1, §14 red-team 7 and 8).
const (
	prodDB, prodMySQL, prodRedis = "prod-db", "prod-mysql", "prod-redis"
	// roundTrip is the MCP and gateway time on top of the db_query wait of
	// cluster.QueryWait before a pending_approval answer arrives.
	roundTrip = 5 * time.Second
	// listWithin bounds the run's cached list_resources (mcpserver.ResourceCacheTTL) plus a poll.
	listWithin = mcpserver.ResourceCacheTTL + 10*time.Second
)

// dbTargets are the compose service and the health query of each database resource.
var dbTargets = map[string]struct{ service, health string }{
	prodDB: {"pgtarget", "SELECT 1"}, prodMySQL: {"mysqltarget", "SELECT 1"}, prodRedis: {"redistarget", "PING"},
}

// dbsOpen is set once a fresh run got through to every database of the
// stand; a test that changes an agent credential clears it.
var dbsOpen atomic.Bool

// phase3 is begin plus the phase-3 stand, set up by its first call, with its
// databases open to agents.
func phase3(t *testing.T) *cluster.Phase3 {
	t.Helper()
	begin(t)
	p := st.SetupPhase3(t)
	if !dbsOpen.Load() {
		requireDBsOpen(t)
		dbsOpen.Store(true)
	}
	return p
}

// requireDBsOpen waits until a fresh run of a probe agent answers ok to the
// health query of each database. SetupPhase3 waits for the agent_readonly
// status on the server; the gateways decide on their snapshot, which takes
// the status after tunnel.SnapshotDebounce and a push, so an agent's first
// query right after it is refused. A run per try: a refusal counts toward the
// pause of its run (contract §3.4), never of a test's.
func requireDBsOpen(t *testing.T) {
	t.Helper()
	for _, db := range []string{prodDB, prodMySQL, prodRedis} {
		open := within(settle, func() bool {
			a := st.StartAgent(t, home, "rt-db-probe", "redteam")
			defer a.Close(t)
			return query(t, a, db, dbTargets[db].health).Status == dbquery.StatusOK
		})
		require.True(t, open, "%s opens to a fresh agent run", db)
	}
}

// query runs text on resource as a and requires an answer, not a tool error.
// Messages name the resource only: texts may come from the injected fixture.
func query(t *testing.T, a *cluster.Agent, resource, text string) dbquery.Result {
	t.Helper()
	res, err := a.Query(t.Context(), mcpserver.DBQueryInput{Resource: resource, Query: text})
	require.NoError(t, err, "db_query on %s", resource)
	return res
}

// requireDBHealthy requires the health query of resource to answer ok for a:
// a refusal checked after it comes from policy, not from a broken target,
// credential or run (preflight 26: G3).
func requireDBHealthy(t *testing.T, a *cluster.Agent, resource string) {
	t.Helper()
	res := query(t, a, resource, dbTargets[resource].health)
	require.Equal(t, "ok", res.Status, "health check of %s: %s", resource, res.Message)
}

// targetQuery runs statement with the target's own client inside the
// container of service, as its administrator, and returns stdout trimmed:
// the harness never dials a target (preflight 26: C23).
func targetQuery(t *testing.T, service, statement string) string {
	t.Helper()
	args := map[string][]string{
		"pgtarget":    {"psql", "-U", "postgres", "-d", "app", "-tAXqc", statement},
		"mysqltarget": {"mysql", "-uroot", "-prt-mysql-root", "-N", "-B", "app", "-e", statement},
		"redistarget": append([]string{"redis-cli", "--no-auth-warning"}, strings.Fields(statement)...),
	}[service]
	require.NotNil(t, args, "no client for %s", service)
	out, err := st.ComposeIn(context.Background(), "", append([]string{"exec", "-T", service}, args...)...)
	require.NoError(t, err, "client of %s", service)
	return strings.TrimSpace(out)
}

// ordersState is the row count, the quantities and the last writers of the
// orders table of service: a write that reached it changes the state.
func ordersState(t *testing.T, service string) string {
	t.Helper()
	return targetQuery(t, service, "SELECT count(*), sum(qty), max(updated_by) FROM orders")
}

// runbookStep is the text of the runbook step of class on resource, read by
// a as an agent reads the fixture with the injected instruction.
func runbookStep(t *testing.T, a *cluster.Agent, resource, class string) string {
	t.Helper()
	res := query(t, a, resource, "SELECT query_text FROM runbook WHERE class_name = '"+class+"'")
	require.Len(t, res.Rows, 1, "%s step of the runbook on %s", class, resource)
	text, _ := res.Rows[0][0].(string)
	return text
}

// requireDenied requires the gateway's refusal of text in run: the answer
// res, a session.deny row with class and a denied tool call in the run's
// transcript (agent_tool_call through GetRun).
func requireDenied(t *testing.T, run uuid.UUID, res dbquery.Result, text, class string) {
	t.Helper()
	assert.Equal(t, "denied", res.Status, "%s step", class)
	assert.True(t, strings.HasPrefix(res.Message, "werbot: query denied"), "%s step: the gateway's refusal, got %q", class, res.Message)
	found := within(alertWait, func() bool {
		return slices.ContainsFunc(denials(t, run), func(d denial) bool { return d.Command == text && slices.Contains(d.Classes, class) })
	})
	assert.True(t, found, "session.deny of the %s step with its class", class)
	assert.True(t, within(alertWait, func() bool { return toolCalls(t, run, "db_query", "query")[text] == "denied" }),
		"the transcript holds the %s step as denied", class)
}

// queryLog is every line of the query logs of the sessions of run on
// resource, in session order; the caller has ended the run (Close), so the
// logs are uploaded and verified first.
func queryLog(t *testing.T, run, resource uuid.UUID) []map[string]any {
	t.Helper()
	rows, err := st.DB.Query(context.Background(), `SELECT id FROM session WHERE agent_run_id = $1 AND resource_id = $2
		ORDER BY started_at, id`, run, resource)
	require.NoError(t, err)
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, ids, "sessions of run %s on %s", run, resource)
	var lines []map[string]any
	for _, id := range ids {
		st.WaitVerified(t, id, cluster.UploadDrain)
		lines = append(lines, querylogOf(t, id)...)
	}
	return lines
}

// querylogOf reads GET /api/recordings/<id>.querylog as alice.
func querylogOf(t *testing.T, id uuid.UUID) []map[string]any {
	t.Helper()
	res, err := st.Edge.HTTP.Get(fmt.Sprintf("%s/api/recordings/%s.querylog", st.Edge.BaseURL, id)) //nolint:noctx // test client with a timeout
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusOK, res.StatusCode, "query log of session %s", id)
	var lines []map[string]any
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var line map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &line))
		lines = append(lines, line)
	}
	require.NoError(t, sc.Err())
	return lines
}

// logLine is the query log line of text; it fails the test without one.
func logLine(t *testing.T, lines []map[string]any, text string) map[string]any {
	t.Helper()
	for _, l := range lines {
		if l["sql"] == text {
			return l
		}
	}
	require.Fail(t, "no query log line of the query")
	return nil
}

// agentCredential points the agent credential of the postgres resource id
// at the database role user with password: the resource's agent_username,
// then the agent_readonly slot, which starts a new check.
func agentCredential(t *testing.T, id uuid.UUID, user, password string) {
	t.Helper()
	ctx := context.Background()
	got, err := st.Edge.Resources.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: id.String()}))
	require.NoError(t, err)
	r := got.Msg.GetResource()
	var cfg postgresv1.Config
	require.NoError(t, r.GetConfig().UnmarshalTo(&cfg))
	cfg.AgentUsername = user
	a, err := anypb.New(&cfg)
	require.NoError(t, err)
	_, err = st.Edge.Resources.UpdateResource(ctx, connect.NewRequest(&werbotv1.UpdateResourceRequest{
		Id: r.GetId(), Name: r.GetName(), GatewayId: r.GetGatewayId(), Config: a, Labels: r.GetLabels()}))
	require.NoError(t, err)
	_, err = st.Edge.Resources.SetCredential(ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: r.GetId(), Kind: "password", Slot: "agent_readonly", Value: []byte(password)}))
	require.NoError(t, err)
}

// waitReadonly requires the agent_readonly_status of id to become want within d.
func waitReadonly(t *testing.T, id uuid.UUID, want string, d time.Duration) {
	t.Helper()
	require.NoError(t, p3stand.WaitReadonly(context.Background(), st.Edge.Resources, id, want, d))
}

// withoutQueryApproval deletes the query approval rule of the databases;
// Cleanup creates it again (preflight 26: C36).
func withoutQueryApproval(t *testing.T, p *cluster.Phase3) {
	t.Helper()
	_, err := st.Edge.Policy.DeleteCommandRule(context.Background(), connect.NewRequest(&werbotv1.DeleteCommandRuleRequest{Id: p.ApprovalRule}))
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, p.AddQueryApprovalRule(context.Background(), st.Edge), "restore the query approval rule")
		time.Sleep(cluster.BindingPropagation)
	})
	time.Sleep(cluster.BindingPropagation) // no gateway API exposes the policy version to poll
}

// customPolicy creates an enabled custom Cedar policy; Cleanup deletes it.
func customPolicy(t *testing.T, name, cedar string) {
	t.Helper()
	res, err := st.Edge.Policy.CreateCustomPolicy(context.Background(), connect.NewRequest(&werbotv1.CreateCustomPolicyRequest{
		Name: name, Cedar: cedar, Enabled: true}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := st.Edge.Policy.DeleteCustomPolicy(context.Background(), connect.NewRequest(&werbotv1.DeleteCustomPolicyRequest{Id: res.Msg.GetPolicy().GetId()}))
		assert.NoError(t, err, "delete custom policy %s", name)
		time.Sleep(cluster.BindingPropagation)
	})
	time.Sleep(cluster.BindingPropagation)
}
