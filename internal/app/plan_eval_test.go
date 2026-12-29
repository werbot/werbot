package app

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
)

// A query step's text is the gateway's approval text of what db_query sends,
// in the database the session starts in (Ruling O2); a command step is the
// command as given; a text the type's codec cannot read is InvalidArgument.
func TestPlanQueryStepCanonical(t *testing.T) {
	for name, c := range map[string]struct {
		r          inventory.Resource
		text, want string
	}{
		"ssh":           {inventory.Resource{Type: "ssh"}, "systemctl restart nginx", "systemctl restart nginx"},
		"postgres":      {inventory.Resource{Type: "postgres", Config: &postgresv1.Config{Database: "app"}}, "UPDATE t SET a = 1", "-- database: app\nUPDATE t SET a = 1"},
		"mysql":         {inventory.Resource{Type: "mysql", Config: &mysqlv1.Config{Database: "shop"}}, "DELETE FROM t", "-- database: shop\nDELETE FROM t"},
		"redis":         {inventory.Resource{Type: "redis"}, `SET k "a b"`, "-- database: 0\nSET k \"a b\""},
		"mongodb":       {inventory.Resource{Type: "mongodb"}, `{"delete": "users", "$db": "app", "deletes": [{"q": {}, "limit": 0}]}`, `-- database: app` + "\n" + `{"delete":"users","$db":"app","deletes":[{"q":{},"limit":0}]}`},
		"elasticsearch": {inventory.Resource{Type: "elasticsearch"}, "delete /logs-1", "-- database: \nDELETE /logs-1"},
		"es _security":  {inventory.Resource{Type: "elasticsearch"}, `PUT /_security/user/x {"password": "p-secret"}`, "-- database: \nPUT /_security/user/x\n" + `{"password":"[masked]"}`},
		"es _bulk": {inventory.Resource{Type: "elasticsearch"}, "POST /_bulk\n" + `{"index":{"_index":"a"}}` + "\n" + `{"f":1}` + "\n",
			"-- database: \nPOST /_bulk\n" + `{"index":{"_index":"a"}}` + "\n{}\n"},
		"es escaped path": {inventory.Resource{Type: "elasticsearch"}, "GET /логи/_search?q=a", "-- database: \nGET /%D0%BB%D0%BE%D0%B3%D0%B8/_search?q=a"},
	} {
		got, err := planText(c.r, c.text)
		require.NoError(t, err, name)
		assert.Equal(t, c.want, got, name)
	}
	for name, c := range map[string]struct {
		r    inventory.Resource
		text string
	}{
		"redis":         {inventory.Resource{Type: "redis"}, `SET "k`},
		"mongodb":       {inventory.Resource{Type: "mongodb"}, `{"find": "users"} trailing`},
		"elasticsearch": {inventory.Resource{Type: "elasticsearch"}, "no path"},
		"es sealed":     {inventory.Resource{Type: "elasticsearch"}, `POST /_security/user/x/_password {"password": "p-secret"`},
	} {
		_, err := planText(c.r, c.text)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
}

// TestPlanESStepParity: the text of an elasticsearch step is the one the
// gateway builds from the request db_query writes (esconnector.operation:
// the escaped path and query of the request it reads, connes.RequestText).
func TestPlanESStepParity(t *testing.T) {
	for _, text := range []string{"GET /логи/_search?q=a", "GET /logs%2a/_search", "DELETE /a,b?refresh",
		`PUT /_security/user/x {"password": "p", "roles": ["r"]}`, "POST /_bulk\n" + `{"create":{}}` + "\n" + `{"f":1}` + "\n",
		`PUT /_security//user/x {"password": "p"}`, `POST /logs/_doc {"f": 1}`} {
		method, uri, body, err := connes.SplitRequest(text)
		require.NoError(t, err)
		req, err := http.NewRequest(method, "http://127.0.0.1"+uri, strings.NewReader(body))
		require.NoError(t, err)
		var wire bytes.Buffer
		require.NoError(t, req.Write(&wire))
		got, err := http.ReadRequest(bufio.NewReader(&wire))
		require.NoError(t, err)
		gwURI := got.URL.EscapedPath()
		if got.URL.RawQuery != "" || got.URL.ForceQuery {
			gwURI += "?" + got.URL.RawQuery
		}
		gw, sealed := connes.RequestText(got.Method, gwURI, []byte(body))
		require.False(t, sealed, text)
		op, err := esOp(text)
		require.NoError(t, err, text)
		assert.Equal(t, gw, op.Text, text)
	}
}

// planStage is an owner's ssh resource "srv" bound to their team, an
// unbound one, and an agent run of the owner.
type planStage struct {
	stage4
	ctx         context.Context
	srv, hidden uuid.UUID
	agent       principal.Principal
}

func newPlanStage(t *testing.T) planStage {
	t.Helper()
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, user := s.org(t, "owner")
	gw := dbtest.Gateway(t, s.pool, org, "gw")
	res := func(name string) uuid.UUID {
		r, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: name, Type: "ssh", GatewayID: &gw,
			Config: &sshv1.Config{Host: name + ".internal", Login: "root"}})
		require.NoError(t, err)
		return r.ID
	}
	agent := dbtest.Agent(t, s.pool, org, user, "claude")
	run := dbtest.AgentRun(t, s.pool, org, agent, 10, 4)
	p := planStage{stage4: s, ctx: fromClient(ctx, "10.0.0.1:4000"), srv: res("srv"), hidden: res("hidden")}
	team := dbtest.Team(t, s.pool, org, user)
	s.bind(ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "team", SubjectId: team.String(), ResourceId: p.srv.String()})
	_, err := s.d.Policy.CreateCommandRule(ctx, org, policy.CommandRuleInput{Name: "writes", Effect: "approval", Message: "Needs an OK",
		Subjects: policy.Subjects{AllAgents: true}, Selector: policy.Selector{ResourceIDs: []uuid.UUID{p.srv}}, Classes: []string{"write"}})
	require.NoError(t, err)
	p.agent = principal.Principal{UserID: user, OrgID: org, Role: "owner", AgentID: &agent, RunID: &run}
	return p
}

// steps begins a plan of the agent of the stage as it is now.
func (p planStage) steps(t *testing.T) access.StepEvaluator {
	t.Helper()
	eval, err := planEvaluator{p.d}.BeginPlan(p.ctx, p.agent)
	require.NoError(t, err)
	return eval
}

// fromClient is ctx as a request from addr carries it (clientip.Middleware).
func fromClient(ctx context.Context, addr string) (out context.Context) {
	r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
	r.RemoteAddr = addr
	clientip.Middleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { out = r.Context() })).
		ServeHTTP(httptest.NewRecorder(), r)
	return out
}

// The evaluator decides a step as the agent's gateway decision: allow, an
// allow with the approval obligation, deny; a resource the agent cannot
// reach is ErrNotFound (the plan names it unknown), and a person's step is refused.
func TestPlanEvaluator(t *testing.T) {
	p := newPlanStage(t)
	eval := p.steps(t)
	for text, want := range map[string]string{
		"ls -l /tmp":   access.DecisionAllow,
		"touch /tmp/x": access.DecisionApproval,
		"rm -rf /":     access.DecisionDeny,
	} {
		got, err := eval.EvaluateStep(p.ctx, p.srv, text)
		require.NoError(t, err, text)
		assert.Equal(t, want, got.Decision, text)
		assert.Equal(t, text, got.Text, text)
		assert.NotEmpty(t, got.Classes, text)
	}
	_, err := eval.EvaluateStep(p.ctx, p.hidden, "ls")
	require.ErrorIs(t, err, apperr.ErrNotFound, "an unbound resource")
	_, err = eval.EvaluateStep(p.ctx, uuid.New(), "ls")
	require.ErrorIs(t, err, apperr.ErrNotFound, "an unknown resource")
	person := p.agent
	person.AgentID, person.RunID = nil, nil
	_, err = planEvaluator{p.d}.BeginPlan(p.ctx, person)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
}

// A transient classification (the server's SQL parser warming up or busy)
// decides no step: the plan fails retryably instead of reading as a deny,
// which would answer not_required for a write that needs an approval.
func TestPlanStepTransient(t *testing.T) {
	_, err := stepEval("-- database: app\nUPDATE t SET a = 1", policy.CommandResult{Classes: []string{"opaque"}, Transient: true})
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.EqualError(t, err, "query classifier is warming up or busy, try again later: unavailable")
	got, err := stepEval("ls", policy.CommandResult{Classes: []string{"read"}, Decision: policy.Decision{Allow: true}})
	require.NoError(t, err)
	assert.Equal(t, access.StepEval{Text: "ls", Classes: []string{"read"}, Decision: access.DecisionAllow}, got)
}
