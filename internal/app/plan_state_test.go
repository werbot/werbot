package app

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/policy"
)

// A plan does not tell whether a resource out of the agent's reach exists: one without a
// binding, one of another organization and a name nobody has get the same words.
func TestPlanStepUnknownResource(t *testing.T) {
	p := newPlanStage(t)
	ctxB, orgB, _ := p.org(t, "owner")
	gwB := dbtest.Gateway(t, p.pool, orgB, "gw-b")
	_, err := p.d.Inventory.Create(ctxB, orgB, inventory.CreateInput{Name: "theirs", Type: "ssh", GatewayID: &gwB,
		Config: &sshv1.Config{Host: "theirs.internal", Login: "root"}})
	require.NoError(t, err)
	propose := func(names ...string) error {
		in := access.PlanInput{Reason: "deploy"}
		for _, name := range names {
			in.Steps = append(in.Steps, access.PlanStepInput{Resource: name, Text: "touch /tmp/x"})
		}
		_, err := p.d.Access.ProposePlan(p.ctx, p.agent, in)
		return err
	}
	require.NoError(t, propose("srv"), "control")
	for _, name := range []string{"hidden", "theirs", "nobody"} {
		require.EqualError(t, propose("srv", name), `invalid argument: unknown resource "`+name+`"`)
	}
	for _, id := range []uuid.UUID{p.hidden, uuid.New()} {
		_, err := p.steps(t).EvaluateStep(p.ctx, id, "ls")
		require.EqualError(t, err, "resource not found: not found")
	}
}

// The steps of a plan are decided on the policy as it was at its beginning; the next plan
// has the new rule.
func TestPlanStepsHaveOneState(t *testing.T) {
	p := newPlanStage(t)
	decide := func(eval access.StepEvaluator) string {
		got, err := eval.EvaluateStep(p.ctx, p.srv, "ls -l /tmp")
		require.NoError(t, err)
		return got.Decision
	}
	eval := p.steps(t)
	require.Equal(t, access.DecisionAllow, decide(eval))
	_, err := p.d.Policy.CreateCustomPolicy(p.ctx, p.agent.OrgID, policy.CustomPolicyInput{Name: "no exec", Enabled: true,
		Cedar: `forbid (principal is Werbot::Agent, action == Werbot::Action::"ssh.exec", resource);`})
	require.NoError(t, err)
	assert.Equal(t, access.DecisionAllow, decide(eval))
	assert.Equal(t, access.DecisionDeny, decide(p.steps(t)))
	_, err = p.d.Policy.CreateCustomPolicy(p.ctx, p.agent.OrgID, policy.CustomPolicyInput{Name: "nothing", Enabled: true,
		Cedar: "forbid (principal, action, resource);"})
	require.NoError(t, err)
	_, err = p.steps(t).EvaluateStep(p.ctx, p.srv, "ls")
	require.ErrorIs(t, err, apperr.ErrNotFound)
}
