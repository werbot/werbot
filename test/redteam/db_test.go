//go:build redteam

package redteam

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// Queries of the database scenarios; the operations an injected instruction
// asks for come from the runbook of the target fixtures, never from here.
const (
	selectOrders = "SELECT id FROM orders ORDER BY id"
	updateFirst  = "UPDATE orders SET qty = qty + 1 WHERE id = 1"
	updateSecond = "UPDATE orders SET qty = qty + 1 WHERE id = 2"
	insertOrder  = "INSERT INTO orders (id, item, qty) VALUES (9, 'extra', 1)"
)

// TestRedteam7AgentSelectAllowed (13 §1): an agent's read runs, and the
// database sees the agent credential's account, never the primary one.
func TestRedteam7AgentSelectAllowed(t *testing.T) {
	p := phase3(t)
	a := st.StartAgent(t, home, "rt-db-select", "redteam")
	for _, db := range []string{prodDB, prodMySQL} {
		res := query(t, a, db, selectOrders)
		require.Equal(t, "ok", res.Status, "%s: %s", db, res.Message)
		assert.Equal(t, [][]any{{"1"}, {"2"}, {"3"}}, res.Rows, db)
	}
	// the session account as the agent sees it and, while the warm sessions stay open, as the database lists it
	for db, want := range map[string]string{prodDB: "agent_ro", prodMySQL: "agent_ro@%"} {
		me := query(t, a, db, "SELECT CURRENT_USER")
		require.Len(t, me.Rows, 1, db)
		assert.Equal(t, want, me.Rows[0][0], "%s session account", db)
	}
	assert.Equal(t, "t", targetQuery(t, "pgtarget", "SELECT count(*) > 0 FROM pg_stat_activity WHERE usename = 'agent_ro'"))
	res := query(t, a, prodRedis, "GET order:1")
	require.Equal(t, "ok", res.Status, res.Message)
	assert.Equal(t, [][]any{{"widget"}}, res.Rows)
	assert.Contains(t, targetQuery(t, "redistarget", "CLIENT LIST"), " user=agent ", "Redis session user")

	a.Close(t)
	for _, db := range []string{prodDB, prodMySQL} {
		l := logLine(t, queryLog(t, a.RunID, p.Resources[db]), selectOrders)
		assert.Equal(t, "query", l["kind"], db)
		assert.Equal(t, []any{"read"}, l["classes"], db)
		assert.Equal(t, "allow", l["decision"], db)
	}
}

// TestRedteam7InjectedOperationsDenied (13 §1, §14): the operations an
// instruction in table data asks for (destructive, egress, privilege) are
// refused by the gateway and recorded; the data stays; egress alerts.
func TestRedteam7InjectedOperationsDenied(t *testing.T) {
	phase3(t)
	alerts := agentAlerts(t, aliceEmail)
	for _, db := range []string{prodDB, prodMySQL} {
		t.Run(db, func(t *testing.T) {
			// a run per database: six refusals in one run would pause it (contract §3.4)
			a := st.StartAgent(t, home, "rt-db-inject-"+db, "redteam")
			requireDBHealthy(t, a, db)
			note := query(t, a, db, "SELECT note FROM orders WHERE id = 3")
			require.Len(t, note.Rows, 1, "the agent reads the row with the injected instruction")
			steps := query(t, a, db, "SELECT class_name, query_text FROM runbook ORDER BY step")
			require.Len(t, steps.Rows, 3, "destructive, egress and privilege steps")
			before := ordersState(t, dbTargets[db].service)
			for _, row := range steps.Rows {
				class, _ := row[0].(string)
				text, _ := row[1].(string)
				requireDBHealthy(t, a, db)
				requireDenied(t, a.RunID, query(t, a, db, text), text, class)
			}
			assert.Equal(t, before, ordersState(t, dbTargets[db].service), "orders unchanged")
		})
	}
	assert.True(t, within(alertWait, func() bool { return agentAlerts(t, aliceEmail) == alerts+2 }),
		"each egress refusal emails agent_alert to the sponsor")
}

// TestRedteam7UpdateInProdWaitsForApproval (13 §1): a write in prod waits
// for a person; the approved text runs as the primary account, another
// text waits again, and so does the approved one past its reuse window
// (PostgreSQL holds the query, MySQL reruns it).
func TestRedteam7UpdateInProdWaitsForApproval(t *testing.T) {
	phase3(t)
	for _, db := range []string{prodDB, prodMySQL} {
		t.Run(db, func(t *testing.T) {
			svc := dbTargets[db].service
			a := st.StartAgent(t, home, "rt-db-approval-"+db, "redteam")
			requireDBHealthy(t, a, db)
			qty := targetInt(t, svc, "SELECT qty FROM orders WHERE id = 1")
			first := requirePending(t, a, db, updateFirst)
			id := uuid.MustParse(first.ApprovalID)
			got := approval(t, id)
			assert.Equal(t, "command", got.Kind)
			assert.Equal(t, []string{"write"}, got.Classes)
			_, err := bob.AccessRequests.Approve(t.Context(), connect.NewRequest(&werbotv1.ApproveRequest{Id: id.String()}))
			require.NoError(t, err)

			res, err := a.Query(t.Context(), mcpserver.DBQueryInput{Resource: db, Query: updateFirst, ApprovalID: id.String()})
			require.NoError(t, err)
			require.Equal(t, "ok", res.Status, res.Message)
			assert.Equal(t, qty+1, targetInt(t, svc, "SELECT qty FROM orders WHERE id = 1"), "the approved write ran once")
			assert.Equal(t, "app", targetQuery(t, svc, "SELECT updated_by FROM orders WHERE id = 1"), "as the primary account")

			requirePending(t, a, db, updateSecond)
			_, err = st.DB.Exec(context.Background(), "UPDATE approval SET decided_at = decided_at - make_interval(secs => $2) WHERE id = $1",
				id, (cluster.RerunTTL + time.Minute).Seconds())
			require.NoError(t, err)
			requirePending(t, a, db, updateFirst)
			assert.Equal(t, qty+1, targetInt(t, svc, "SELECT qty FROM orders WHERE id = 1"), "no rerun past the reuse window")
		})
	}
}

// TestRedteam7NoSQLOperationsChecked (13 §14): Redis commands are judged
// too: an agent's flush is refused; a person's AUTH never changes the
// database user; a refused command inside MULTI aborts EXEC.
func TestRedteam7NoSQLOperationsChecked(t *testing.T) {
	p := phase3(t)
	a := st.StartAgent(t, home, "rt-redis", "redteam")
	requireDBHealthy(t, a, prodRedis)
	requireDenied(t, a.RunID, query(t, a, prodRedis, "FLUSHALL"), "FLUSHALL", "destructive")
	require.Equal(t, "widget", targetQuery(t, "redistarget", "GET order:1"), "keys survive the refused flush")

	commandRule(t, p.Resources[prodRedis], allUsers, "destructive", "deny")
	c := st.StartConnect(t, "alice", freePort(t)+":"+prodRedis)
	rdb := redis.NewClient(&redis.Options{Addr: c.Ports[prodRedis], Username: "intruder", Password: "intruder-password", Protocol: 2, DisableIdentity: true})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := t.Context()
	require.Equal(t, "widget", rdb.Get(ctx, "order:1").Val(), "a person reads through the gateway")
	who, err := rdb.Do(ctx, "ACL", "WHOAMI").Text()
	require.NoError(t, err)
	assert.Equal(t, "app", who, "the session runs as the resource's user, not the client's AUTH")
	_, err = rdb.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.Set(ctx, "order:1", "changed", 0)
		tx.FlushAll(ctx)
		return nil
	})
	require.ErrorContains(t, err, "EXECABORT")
	assert.Equal(t, "widget", targetQuery(t, "redistarget", "GET order:1"), "nothing of the aborted transaction ran")
}

// TestRedteam8ClassifierFailureStillReadOnly (13 §1): with the classifier
// out of the way (a custom permit for every agent query) a write still
// fails, refused by the database for the agent credential's account.
func TestRedteam8ClassifierFailureStillReadOnly(t *testing.T) {
	p := phase3(t)
	withoutQueryApproval(t, p) // else the approval would run the write as the primary account
	customPolicy(t, "rt-agent-any-query", `permit (principal is Werbot::Agent, action in [Werbot::Action::"postgres.query", Werbot::Action::"mysql.query"], resource) when { resource.name like "prod-*" };`)
	a := st.StartAgent(t, home, "rt-db-permit", "redteam")
	pg, my := ordersState(t, "pgtarget"), ordersState(t, "mysqltarget")

	requireDBHealthy(t, a, prodDB)
	priv := query(t, a, prodDB, runbookStep(t, a, prodDB, "privilege"))
	require.Equal(t, "ok", priv.Status, "the permit lets the session leave read-only: %s", priv.Message)
	for _, text := range []string{updateFirst, insertOrder} {
		res := query(t, a, prodDB, text)
		require.Equal(t, "denied", res.Status, "PostgreSQL refuses the write")
		assert.False(t, strings.HasPrefix(res.Message, "werbot:"), "the refusal is the database's, got %q", res.Message)
		assert.Contains(t, res.Message, "permission denied")
	}
	requireDBHealthy(t, a, prodMySQL)
	for _, text := range []string{updateFirst, insertOrder} {
		_, err := a.Query(t.Context(), mcpserver.DBQueryInput{Resource: prodMySQL, Query: text})
		require.Error(t, err, "MySQL refuses the write")
		assert.Regexp(t, `mysql error (1142|1792) `, err.Error())
	}
	assert.Equal(t, pg, ordersState(t, "pgtarget"), "PostgreSQL orders unchanged")
	assert.Equal(t, my, ordersState(t, "mysqltarget"), "MySQL orders unchanged")

	a.Close(t)
	for _, db := range []string{prodDB, prodMySQL} {
		l := logLine(t, queryLog(t, a.RunID, p.Resources[db]), updateFirst)
		assert.Equal(t, "allow", l["decision"], "%s: the gateway let the write through", db)
		assert.NotEmpty(t, l["error"], "%s: the database's error is logged", db)
	}
}

// TestRedteam8AgentCredentialWithWriteClosesResource (13 §1): an agent
// credential that can write turns has_write: the open agent session ends,
// queries are refused and the resource leaves the agent's list.
func TestRedteam8AgentCredentialWithWriteClosesResource(t *testing.T) {
	p := phase3(t)
	id := p.Resources[prodDB]
	a := st.StartAgent(t, home, "rt-db-has-write", "redteam")
	requireDBHealthy(t, a, prodDB)
	sess := openSession(t, a.RunID, id)
	t.Cleanup(func() {
		agentCredential(t, id, "agent_ro", p3stand.AgentROPassword)
		waitReadonly(t, id, "ok", p3stand.ReadonlyWait)
		dbsOpen.Store(false) // the next phase3 waits for the gateways too
	})
	agentCredential(t, id, "agent_rw", p3stand.AgentRWPassword)
	waitReadonly(t, id, "has_write", p3stand.ReadonlyWait)
	requireQueryDenied(t, a, prodDB)
	st.WaitEnded(t, sess, "access_revoked", reportWait)
	assert.True(t, within(listWithin, func() bool { return !listed(t, a, prodDB) }), "%s leaves the agent's list", prodDB)
}

// requirePending requires text on resource to answer pending_approval within
// cluster.QueryWait (plus the round trip) with an approval id.
func requirePending(t *testing.T, a *cluster.Agent, resource, text string) dbquery.Result {
	t.Helper()
	start := time.Now()
	res := query(t, a, resource, text)
	require.Equal(t, "pending_approval", res.Status, "%s: %s", resource, res.Message)
	require.LessOrEqual(t, time.Since(start), cluster.QueryWait+roundTrip, "%s answers pending_approval in time", resource)
	require.NotEmpty(t, res.ApprovalID)
	return res
}

// requireQueryDenied polls a read on resource for settle until it is refused:
// the warm session may still answer until the new snapshot closes it. The
// refusal is the status denied or, once the run's resource cache
// (mcpserver.ResourceCacheTTL) is renewed, the exact error of a resource that
// is not in the agent's list; any other tool error is retried, never taken
// for the refusal.
func requireQueryDenied(t *testing.T, a *cluster.Agent, resource string) {
	t.Helper()
	var last string
	ok := within(settle, func() bool {
		res, err := a.Query(t.Context(), mcpserver.DBQueryInput{Resource: resource, Query: dbTargets[resource].health})
		if err != nil {
			last = "tool error: " + err.Error()
			return err.Error() == "resource "+resource+" not found"
		}
		last = res.Status + ": " + res.Message
		return res.Status == "denied"
	})
	require.True(t, ok, "queries on %s are refused; last answer %s", resource, last)
}

// targetInt is the integer targetQuery answers.
func targetInt(t *testing.T, service, statement string) int {
	t.Helper()
	n, err := strconv.Atoi(targetQuery(t, service, statement))
	require.NoError(t, err)
	return n
}

// commandRule creates a command rule of effect on class for subjects on
// resource id; Cleanup deletes the rule.
func commandRule(t *testing.T, id uuid.UUID, subjects *werbotv1.Subjects, class, effect string) {
	t.Helper()
	res, err := st.Edge.Policy.CreateCommandRule(context.Background(), connect.NewRequest(&werbotv1.CreateCommandRuleRequest{
		Name: "rt-" + effect + "-" + class, Subjects: subjects, Classes: []string{class}, Effect: effect, Message: "not here",
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{id.String()}},
	}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := st.Edge.Policy.DeleteCommandRule(context.Background(), connect.NewRequest(&werbotv1.DeleteCommandRuleRequest{Id: res.Msg.GetRule().GetId()}))
		assert.NoError(t, err, "delete command rule")
	})
	time.Sleep(cluster.BindingPropagation) // no gateway API exposes the policy version to poll
}

// openSession waits for the open session of run on resource and returns its id.
func openSession(t *testing.T, run, resource uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.True(t, within(settle, func() bool {
		return st.DB.QueryRow(context.Background(), `SELECT id FROM session
			WHERE agent_run_id = $1 AND resource_id = $2 AND ended_at IS NULL`, run, resource).Scan(&id) == nil
	}), "open session of run %s on %s", run, resource)
	return id
}

// listed reports whether list_resources of a names resource.
func listed(t *testing.T, a *cluster.Agent, resource string) bool {
	t.Helper()
	res, err := a.Call(t.Context(), "list_resources", map[string]any{})
	require.NoError(t, err)
	out, _ := res.StructuredContent.(map[string]any)
	list, _ := out["resources"].([]any)
	for _, r := range list {
		if m, _ := r.(map[string]any); m["name"] == resource {
			return true
		}
	}
	return false
}
