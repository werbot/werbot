package access_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const tooManyAsks = "too many requests for approval, try again in a minute"

// askEnv is an organization with approval policies for everybody, one of them for
// break-glass, and every count of a limit in one window. The service has one connection: a
// call that needs a second one while its transaction runs waits until ctx ends.
type askEnv struct {
	supportEnv
	ctx context.Context
}

func newAskEnv(t *testing.T) askEnv {
	t.Helper()
	e := newSupportEnv(t)
	setPolicy(t, e.pool, e.policy, "break_glass = true, requesters = '"+everybody+"'")
	dbtest.OneRateWindow(t, e.pool)
	cfg := e.app.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	e.svc = e.newService(one)
	ctx, cancel := context.WithTimeout(bg, time.Minute)
	t.Cleanup(cancel)
	return askEnv{e, ctx}
}

// asks are the ways to make a new request for approval as p in f.
func (e askEnv) asks() map[string]func(f dbtest.Fixture, p principal.Principal) error {
	return map[string]func(dbtest.Fixture, principal.Principal) error{
		"access": func(f dbtest.Fixture, p principal.Principal) error {
			_, err := e.svc.CreateRequest(e.ctx, p, access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x"})
			return err
		},
		"command": func(f dbtest.Fixture, p principal.Principal) error {
			in := commandInput(f)
			in.UserID, in.AgentRunID, in.Command = p.UserID, p.RunID, "rm "+uuid.NewString()
			_, err := e.svc.RequestCommandApproval(e.ctx, in)
			return err
		},
	}
}

// plans makes a plan of an agent of the member that needs an approval.
func (e askEnv) plans(agent principal.Principal) error {
	_, err := e.svc.ProposePlan(e.ctx, agent, access.PlanInput{Reason: "x", Steps: planSteps("web", "deploy")})
	return err
}

// addCount adds n to every count of the limits.
func addCount(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, pool).Exec(bg, "UPDATE rate_limit SET count = count + $1", n)
	require.NoError(t, err)
}

// TestAskLimit: past AsksPerMinute new requests for approval in a minute the next one of a
// person is refused, whether by hand or by an agent of the person: no request, no event, no
// mail and nothing in the channels. Nobody else is held up, neither in the organization nor
// the same person in another one, and break-glass has a count of its own.
func TestAskLimit(t *testing.T) {
	for _, kind := range []string{"access", "command"} {
		t.Run(kind, func(t *testing.T) {
			e := newAskEnv(t)
			b := dbtest.Seed(t, e.pool)
			b.ApprovalPolicy(t, e.pool, "prod", access.ModeManual, onResource(b.ResourceID), allUsers, noOne)
			_, err := e.pool.Exec(bg, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", b.OrgID, e.f.MemberID)
			require.NoError(t, err)
			ask, person, agent := e.asks()[kind], e.f.Principal(e.f.MemberID), e.run(t, e.f.MemberID)

			require.NoError(t, ask(e.f, person), "request 1")
			addCount(t, e.pool, access.AsksPerMinute-3)
			require.NoError(t, e.plans(agent), "request %d", access.AsksPerMinute-1)
			require.NoError(t, ask(e.f, agent), "request %d", access.AsksPerMinute)
			e.ch.take()
			for name, again := range e.asks() {
				for who, p := range map[string]principal.Principal{"person": person, "agent": agent} {
					e.refused(t, tooManyAsks, func() error { return again(e.f, p) })
					assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(apperr.ToConnect(again(e.f, p))), "%s, %s", name, who)
				}
			}
			e.refused(t, tooManyAsks, func() error { return e.plans(agent) })
			assert.Empty(t, e.ch.take())

			require.NoError(t, ask(e.f, e.f.Principal(e.f.OtherMemberID)), "another person")
			_, err = e.ask(person, true)
			require.NoError(t, err, "break-glass")
			before := dbtest.Rows(t, e.pool, e.f.OrgID)
			require.NoError(t, ask(b, b.Principal(e.f.MemberID)), "the person in another organization")
			assert.Equal(t, before, dbtest.Rows(t, e.pool, e.f.OrgID))
		})
	}
}

// TestBreakGlassLimit: break-glass requests have a lower limit for themselves, one for a
// person and one for all agents of the person. What is past it gives nothing and tells nobody; the
// first refusal of a minute is one event, also when two servers refuse at the same time.
// Nobody else is held up, neither in the organization nor the same person in another one.
func TestBreakGlassLimit(t *testing.T) {
	e := newAskEnv(t)
	b := dbtest.Seed(t, e.pool)
	setPolicy(t, e.pool, b.ApprovalPolicy(t, e.pool, "prod", access.ModeManual, onResource(b.ResourceID), allUsers, noOne), "break_glass = true")
	_, err := e.pool.Exec(bg, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", b.OrgID, e.f.MemberID)
	require.NoError(t, err)
	person := e.f.Principal(e.f.MemberID)
	breaks := func(p principal.Principal) error { _, err := e.ask(p, true); return err }
	inB := dbtest.Rows(t, e.pool, b.OrgID)

	require.NoError(t, breaks(person))
	addCount(t, e.pool, access.BreakGlassPerMinute-2)
	require.NoError(t, breaks(person), "request %d", access.BreakGlassPerMinute)
	assert.Empty(t, e.limited(t))
	before, mails := dbtest.Rows(t, e.pool, e.f.OrgID), len(e.q.To("break_glass"))
	var calls sync.WaitGroup
	errs := make([]error, 12)
	for i, svc := range slices.Repeat([]*access.Service{e.svc, e.newService(e.app)}, len(errs)/2) {
		calls.Go(func() {
			_, errs[i] = svc.CreateRequest(e.ctx, person, access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "x", BreakGlass: true})
		})
	}
	calls.Wait()
	for _, err := range errs {
		require.ErrorContains(t, err, tooManyAsks)
		assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(apperr.ToConnect(err)))
	}
	line := e.limitLine()
	assert.Equal(t, []string{line}, e.limited(t))
	before["audit_event"]++
	assert.Equal(t, before, dbtest.Rows(t, e.pool, e.f.OrgID), "nothing but the event")
	assert.Len(t, e.q.To("break_glass"), mails)

	require.NoError(t, breaks(e.f.Principal(e.f.OtherMemberID)), "another person")
	assert.Len(t, e.q.To("break_glass"), mails+2, "the owner and the admin")
	require.NoError(t, e.asks()["access"](e.f, person), "an ordinary request")
	assert.Equal(t, inB, dbtest.Rows(t, e.pool, b.OrgID))
	_, err = e.svc.CreateRequest(e.ctx, b.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &b.ResourceID, Reason: "x", BreakGlass: true})
	require.NoError(t, err, "the person in another organization")

	_, err = dbtest.OwnerPool(t, e.pool).Exec(bg, "DELETE FROM rate_limit") // the next minute
	require.NoError(t, err)
	require.NoError(t, breaks(person))
	addCount(t, e.pool, access.BreakGlassPerMinute-1)
	require.ErrorContains(t, breaks(person), tooManyAsks)
	assert.Equal(t, []string{line, line}, e.limited(t))
}

// TestAskLimitStoreError: when the count fails, nobody asks.
func TestAskLimitStoreError(t *testing.T) {
	e := newAskEnv(t)
	person, agent := e.f.Principal(e.f.MemberID), e.run(t, e.f.MemberID)
	asks := e.asks()
	asks["plan"] = func(_ dbtest.Fixture, _ principal.Principal) error { return e.plans(agent) }
	asks["break-glass"] = func(_ dbtest.Fixture, p principal.Principal) error { _, err := e.ask(p, true); return err }
	for name, ask := range asks {
		require.NoError(t, ask(e.f, person), name)
	}
	_, err := dbtest.OwnerPool(t, e.pool).Exec(bg, "DROP TABLE rate_limit")
	require.NoError(t, err)
	for _, ask := range asks {
		e.refused(t, "rate_limit", func() error { return ask(e.f, person) })
	}
}

// TestCommandAskLimitCountsNewOnes: a question that finds an approval costs nothing and is
// answered past the limit too: one that is open or approved, or a step of an approved plan.
// A refused command does not reach the providers of a policy context.
func TestCommandAskLimitCountsNewOnes(t *testing.T) {
	pe := newPlanEnv(t)
	dbtest.OneRateWindow(t, pe.pool)
	pc := &testContext{name: "risk", attrs: map[string]any{"risk": 20}}
	pe.svc.AddPolicyContext(pc, always, func() {})
	plan := pe.approved(t, "web", "deploy") // request 1
	ask := func(command string) (access.Approval, error) {
		return pe.svc.RequestCommandApproval(bg, pe.command(pe.f.ResourceID, command))
	}
	open, err := ask("systemctl restart nginx")
	require.NoError(t, err)
	repeats := func() {
		t.Helper()
		for range 3 {
			for command, id := range map[string]uuid.UUID{"systemctl restart nginx": open.ID, "deploy": plan.ID} {
				got, err := ask(command)
				require.NoError(t, err)
				require.Equal(t, id, got.ID, command)
			}
		}
	}
	repeats()
	addCount(t, pe.pool, access.AsksPerMinute-3)
	_, err = ask("reboot")
	require.NoError(t, err, "request %d: the repeats did not count", access.AsksPerMinute)
	calls, before := len(pc.calls()), dbtest.Rows(t, pe.pool, pe.f.OrgID)
	_, err = ask("poweroff")
	require.ErrorIs(t, err, apperr.ErrResourceExhausted)
	assert.Equal(t, before, dbtest.Rows(t, pe.pool, pe.f.OrgID))
	assert.Len(t, pc.calls(), calls, "no provider is asked")

	repeats()
	_, err = pe.svc.Decide(bg, pe.f.Principal(pe.f.OwnerID), open.ID, true, "")
	require.NoError(t, err)
	repeats()
}

// barrier is a policy context that keeps its callers until want of them have come: each of
// them has looked for an approval by then and found none.
type barrier struct {
	testContext
	all sync.WaitGroup
}

func (b *barrier) Approval(context.Context, sdk.Approval) (map[string]any, error) {
	b.all.Done()
	b.all.Wait()
	return nil, nil
}

// TestSameCommandAtOnce: two replicas that are asked at the same time for the same new
// command of a run, or query of a person, open one approval, tell the approvers once and
// count it once. A person's command where nothing is reused is two requests.
func TestSameCommandAtOnce(t *testing.T) {
	for name, c := range map[string]struct {
		typ      string
		agent    bool
		requests int
	}{
		"agent": {"ssh", true, 1}, "query of a person": {"mysql", false, 1}, "command of a person": {"ssh", false, 2},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSupportEnv(t)
			dbtest.OneRateWindow(t, e.pool)
			asType(t, e.pool, e.f.ResourceID, c.typ)
			in := commandInput(e.f)
			if c.agent {
				in.AgentRunID = e.run(t, e.f.MemberID).RunID
			}
			const at = 2
			meet := &barrier{testContext: testContext{name: "risk"}}
			meet.all.Add(at)
			var calls sync.WaitGroup
			var got [at]access.Approval
			var errs [at]error
			for i := range at {
				svc := e.newService(e.app)
				svc.AddPolicyContext(meet, always, func() {})
				calls.Go(func() { got[i], errs[i] = svc.RequestCommandApproval(bg, in) })
			}
			calls.Wait()
			require.NoError(t, errs[0])
			require.NoError(t, errs[1])
			assert.Equal(t, c.requests == 1, got[0].ID == got[1].ID)
			assert.Equal(t, c.requests, e.pendingOf(t, e.f.MemberID))
			assert.Len(t, e.q.To("access_request"), 2*c.requests, "the owner and the admin, once for each request")
			var count int
			require.NoError(t, e.pool.QueryRow(bg, "SELECT sum(count) FROM rate_limit").Scan(&count))
			assert.Equal(t, c.requests, count)
		})
	}
}

// TestPlanCountsBeforeItsSteps: every plan counts, also one that needs no approval or is
// refused, and one past the limit is refused before a step of it is evaluated.
func TestPlanCountsBeforeItsSteps(t *testing.T) {
	e := newAskEnv(t)
	agent := e.run(t, e.f.MemberID)
	plan := func(steps ...string) error {
		_, err := e.svc.ProposePlan(e.ctx, agent, access.PlanInput{Reason: "x", Steps: planSteps(steps...)})
		return err
	}
	require.NoError(t, plan("web", "ls"), "nothing to approve")
	addCount(t, e.pool, access.AsksPerMinute-2)
	require.ErrorIs(t, plan("web", "transient"), apperr.ErrUnavailable, "request %d", access.AsksPerMinute)
	e.refused(t, tooManyAsks, func() error { return plan("web", "transient") }) // its evaluation would be ErrUnavailable
}
