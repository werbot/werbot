package access_test

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// bodySum is the hex SHA-256 of some body.
var bodySum = strings.Repeat("0a", 32)

// siteResource adds the site resource "cloud".
func (e planEnv) siteResource(t *testing.T) uuid.UUID {
	t.Helper()
	id := e.queryResource(t, "cloud")
	_, err := dbtest.SystemPool(t, e.pool).Exec(bg, "UPDATE resource SET type = 'site', category = 'web' WHERE id = $1", id)
	require.NoError(t, err)
	return id
}

// TestProposePlanRequestStep: a request step is stored with the text the
// evaluator gives it, and the approved plan covers exactly that text; a step
// has a text or a request, never both or none.
func TestProposePlanRequestStep(t *testing.T) {
	e := newPlanEnv(t)
	site := e.siteResource(t)
	step := func(r access.PlanRequest) access.PlanInput {
		return access.PlanInput{Reason: "deploy", Steps: []access.PlanStepInput{{Resource: "cloud", Request: &r}}}
	}
	valid := access.PlanRequest{Method: "POST", Path: "/api/x?a=1", BodySHA256: bodySum}
	a, err := e.svc.ProposePlan(bg, e.p, step(valid))
	require.NoError(t, err)
	want := "POST /api/x?a=1\nbody sha256: " + bodySum
	require.Len(t, a.Steps, 1)
	assert.Equal(t, access.PlanStep{ResourceID: site, Resource: "cloud", Text: want, SHA256: textSum(want), Classes: []string{"write"},
		Decision: access.DecisionApproval}, a.Steps[0])
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), a.ID, true, "")
	require.NoError(t, err)
	got, err := e.svc.RequestCommandApproval(bg, e.command(site, want))
	require.NoError(t, err)
	assert.Equal(t, a.ID, got.ID, "covered by the plan")
	for _, other := range []string{"POST /api/x?a=1", "POST /api/x?a=2\nbody sha256: " + bodySum, "PUT /api/x?a=1\nbody sha256: " + bodySum} {
		got, err = e.svc.RequestCommandApproval(bg, e.command(site, other))
		require.NoError(t, err)
		assert.NotEqual(t, a.ID, got.ID, other)
	}

	_, err = e.svc.ProposePlan(bg, e.p, step(access.PlanRequest{Method: "GET", Path: "/" + strings.Repeat("x", access.PlanMaxPath-1)}))
	require.NoError(t, err, "the longest path, no body")
	before := approvals(t, e.pool)
	for name, r := range map[string]access.PlanRequest{
		"no method":            {Path: "/x"},
		"method in lower case": {Method: "post", Path: "/x"},
		"method too long":      {Method: strings.Repeat("A", 17), Path: "/x"},
		"CONNECT":              {Method: "CONNECT", Path: "/x"},
		"no path":              {Method: "GET"},
		"a URL":                {Method: "GET", Path: "https://app.example.test/x"},
		"path too long":        {Method: "GET", Path: "/" + strings.Repeat("x", access.PlanMaxPath)},
		"hash not hex":         {Method: "POST", Path: "/x", BodySHA256: "zz"},
		"hash in upper case":   {Method: "POST", Path: "/x", BodySHA256: strings.ToUpper(bodySum)},
		"refused by evaluator": {Method: "GET", Path: "/refused"},
	} {
		_, err := e.svc.ProposePlan(bg, e.p, step(r))
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	both := step(valid)
	both.Steps[0].Text = "ls"
	for name, in := range map[string]access.PlanInput{"both": both, "none": {Steps: []access.PlanStepInput{{Resource: "cloud"}}}} {
		_, err := e.svc.ProposePlan(bg, e.p, in)
		assert.EqualError(t, err, "invalid argument: step needs exactly one of text or request", name)
	}
	e.plans.hidden[site] = true
	_, err = e.svc.ProposePlan(bg, e.p, step(valid))
	assert.EqualError(t, err, `invalid argument: unknown resource "cloud"`)
	assert.Equal(t, before, approvals(t, e.pool), "a refused plan stores nothing")
}

// TestProposePlanRequestTotal: the paths count to the size of the plan.
func TestProposePlanRequestTotal(t *testing.T) {
	e := newPlanEnv(t)
	e.siteResource(t)
	in := access.PlanInput{Steps: make([]access.PlanStepInput, 33)}
	for i := range in.Steps {
		in.Steps[i] = access.PlanStepInput{Resource: "cloud", Request: &access.PlanRequest{Method: "GET", Path: "/" + strings.Repeat("x", access.PlanMaxPath-1)}}
	}
	_, err := e.svc.ProposePlan(bg, e.p, in)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "plan steps exceed 262144 bytes")
	in.Steps = in.Steps[:32]
	_, err = e.svc.ProposePlan(bg, e.p, in)
	require.NoError(t, err)
}

// TestPlanRequestStepTooLong: a request step whose escaped text the gateway
// could not approve is refused, and the error says that it is a request.
func TestPlanRequestStepTooLong(t *testing.T) {
	e := newPlanEnv(t)
	e.siteResource(t)
	propose := func(spaces int) error {
		_, err := e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: []access.PlanStepInput{{Resource: "cloud",
			Request: &access.PlanRequest{Method: "GET", Path: "/" + strings.Repeat(" ", spaces)}}}})
		return err
	}
	fits := (access.PlanMaxQueryText - len("GET /\nbody sha256: ")) / len("%20")
	require.NoError(t, propose(fits))
	err := propose(fits + 1)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "request step exceeds 16384 bytes of approval text")
}

// TestProposePlanRequestRPC: the request of a step reaches the service; the
// answer has its text and no request.
func TestProposePlanRequestRPC(t *testing.T) {
	e := newPlanEnv(t)
	e.siteResource(t)
	res, err := access.NewPlanHandler(e.svc).ProposePlan(principal.With(bg, e.p), connect.NewRequest(&werbotv1.ProposePlanRequest{
		Steps: []*werbotv1.PlanStep{{Resource: "web", Text: "ls"},
			{Resource: "cloud", Request: &werbotv1.PlanRequest{Method: "PUT", Path: "/x?a=1", BodySha256: bodySum}}}}))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetSteps(), 2)
	assert.Equal(t, "ls", res.Msg.GetSteps()[0].GetText())
	assert.Equal(t, "PUT /x?a=1\nbody sha256: "+bodySum, res.Msg.GetSteps()[1].GetText())
	assert.Nil(t, res.Msg.GetSteps()[1].GetRequest())
}
