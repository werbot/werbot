package access_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// fakePlans evaluates plan steps by text: "ls" is allowed (read), "rm -rf /"
// denied (destructive), anything else needs an approval (write). A step on a
// query resource gets the canonical text "-- database: app\n<text>"; one in
// hidden is out of the principal's reach. begun counts the plans and evaluated
// the steps with a text, gone is an agent that is no more.
type fakePlans struct {
	query, hidden map[uuid.UUID]bool
	begun         int
	evaluated     int
	gone          bool
}

func (f *fakePlans) BeginPlan(context.Context, principal.Principal) (access.StepEvaluator, error) {
	if f.gone {
		return nil, fmt.Errorf("agent not found: %w", apperr.ErrNotFound)
	}
	f.begun++
	return f, nil
}

func (f *fakePlans) EvaluateStep(_ context.Context, resourceID uuid.UUID, text string) (access.StepEval, error) {
	f.evaluated++
	if f.hidden[resourceID] {
		return access.StepEval{}, fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	}
	if f.query[resourceID] {
		return access.StepEval{Text: canonical(text), Classes: []string{"write"}, Decision: access.DecisionApproval}, nil
	}
	switch text {
	case "transient":
		return access.StepEval{}, fmt.Errorf("query classifier is warming up or busy, try again later: %w", apperr.ErrUnavailable)
	case "ls":
		return access.StepEval{Text: text, Classes: []string{"read"}, Decision: access.DecisionAllow}, nil
	case "rm -rf /":
		return access.StepEval{Text: text, Classes: []string{"destructive"}, Decision: access.DecisionDeny}, nil
	}
	return access.StepEval{Text: text, Classes: []string{"write"}, Decision: access.DecisionApproval}, nil
}

// EvaluateRequest gives a request step the gateway's approval text of a site
// request with a body, spaces escaped, and asks for an approval; the path
// "/refused" is refused.
func (f *fakePlans) EvaluateRequest(_ context.Context, resourceID uuid.UUID, r access.PlanRequest) (access.StepEval, error) {
	switch {
	case f.hidden[resourceID]:
		return access.StepEval{}, fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	case r.Path == "/refused":
		return access.StepEval{}, fmt.Errorf("request step: ambiguous path: %w", apperr.ErrInvalidArgument)
	}
	return access.StepEval{Text: r.Method + " " + strings.ReplaceAll(r.Path, " ", "%20") + "\nbody sha256: " + r.BodySHA256, Classes: []string{"write"},
		Decision: access.DecisionApproval}, nil
}

// canonical is the approval text the fake gives a query step.
func canonical(query string) string { return "-- database: app\n" + query }

// planEnv is a Service with plans and a running run of an agent of MemberID.
type planEnv struct {
	svc   *access.Service
	app   *pgxpool.Pool // werbot_app: for a Service of the test
	pool  *pgxpool.Pool // werbot_system: raw SQL
	f     dbtest.Fixture
	q     *dbtest.Mails
	set   *fakeSettings
	plans *fakePlans
	run   uuid.UUID
	p     principal.Principal // the run token of the agent
}

func newPlanEnv(t *testing.T) planEnv {
	t.Helper()
	app, pool, f, q, set := newTestBase(t)
	plans := &fakePlans{query: map[uuid.UUID]bool{}, hidden: map[uuid.UUID]bool{}}
	e := planEnv{svc: access.New(app, q, set, access.Config{WebURL: "https://werbot.test", Plans: plans}),
		app: app, pool: pool, f: f, q: q, set: set, plans: plans}
	e.run, e.p = e.agentRun(t, f.MemberID, "claude")
	return e
}

// agentRun is a running run of a new agent of sponsor and its run token.
func (e planEnv) agentRun(t *testing.T, sponsor uuid.UUID, name string) (uuid.UUID, principal.Principal) {
	t.Helper()
	agent := dbtest.Agent(t, e.pool, e.f.OrgID, sponsor, name)
	run := dbtest.AgentRun(t, e.pool, e.f.OrgID, agent, 100, 4)
	p := e.f.Principal(sponsor)
	p.AgentID, p.RunID = &agent, &run
	return run, p
}

// queryResource adds a postgres resource name whose steps are queries.
func (e planEnv) queryResource(t *testing.T, name string) uuid.UUID {
	t.Helper()
	id := dbtest.Resource(t, e.pool, e.f.OrgID, name, nil)
	_, err := e.pool.Exec(bg, "UPDATE resource SET type = 'postgres', category = 'databases' WHERE id = $1", id)
	require.NoError(t, err)
	e.plans.query[id] = true
	return id
}

// propose proposes steps (resource, text pairs) for e.p.
func (e planEnv) propose(t *testing.T, ttl time.Duration, pairs ...string) access.Approval {
	t.Helper()
	a, err := e.svc.ProposePlan(bg, e.p, access.PlanInput{Reason: "deploy", Steps: planSteps(pairs...), TTL: ttl})
	require.NoError(t, err)
	return a
}

// approved proposes steps and approves the plan as the owner.
func (e planEnv) approved(t *testing.T, pairs ...string) access.Approval {
	t.Helper()
	a := e.propose(t, 0, pairs...)
	out, err := e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), a.ID, true, "")
	require.NoError(t, err)
	return out
}

// command is a command approval request of the run on resource.
func (e planEnv) command(resource uuid.UUID, text string) access.CommandApprovalInput {
	return access.CommandApprovalInput{OrgID: e.f.OrgID, UserID: e.p.UserID, ResourceID: resource, InstanceID: e.f.InstanceID,
		AgentRunID: &e.run, Command: text, Classes: []string{"write"}}
}

func planSteps(pairs ...string) []access.PlanStepInput {
	out := make([]access.PlanStepInput, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, access.PlanStepInput{Resource: pairs[i], Text: pairs[i+1]})
	}
	return out
}

func approvals(t *testing.T, pool *pgxpool.Pool) (n int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(bg, "SELECT count(*) FROM approval").Scan(&n))
	return n
}

func textSum(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}
