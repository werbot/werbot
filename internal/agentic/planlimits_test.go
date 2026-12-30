package agentic_test

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// agentPlans allows each organization a number of agents and counts the
// questions; an organization without an entry has no limit.
type agentPlans struct {
	allowed map[uuid.UUID]int64
	asked   atomic.Int32
	db      *pgxpool.Pool // set: every answer needs a connection of it
}

func (p *agentPlans) Plan(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	p.asked.Add(1)
	if p.db != nil {
		if err := p.db.Ping(ctx); err != nil {
			return sdk.Plan{}, err
		}
	}
	n, ok := p.allowed[orgID]
	if !ok {
		return sdk.Plan{}, nil
	}
	return sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitActiveAgents: n}}, nil
}

// limitedService is a Service on pool whose organizations may have allowed agents.
func limitedService(t *testing.T, pool *pgxpool.Pool, allowed map[uuid.UUID]int64) (*agentic.Service, *limits.Service, *agentPlans) {
	t.Helper()
	src := &agentPlans{allowed: allowed}
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(src))
	lim := limits.New(plans)
	return agentic.New(pool, &dbtest.Mails{}, agentic.Config{PlanLimits: lim}), lim, src
}

// twoOrgs is a fresh database with the organizations a and b.
func twoOrgs(t *testing.T) (pool, sys *pgxpool.Pool, a, b dbtest.Fixture) {
	t.Helper()
	pool, _ = dbtest.New(t)
	return pool, dbtest.SystemPool(t, pool), dbtest.Seed(t, pool), dbtest.Seed(t, pool)
}

func assertAgentLimit(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, sdk.ErrLimitReached)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.EqualError(t, err, "plan limit reached: active_agents")
}

// agentNames lists the agents of orgID by name.
func agentNames(t *testing.T, sys *pgxpool.Pool, orgID uuid.UUID) []string {
	t.Helper()
	rows, err := sys.Query(bg, "SELECT name FROM agent WHERE org_id = $1 ORDER BY name", orgID)
	require.NoError(t, err)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return names
}

// unused makes agent id one that was created 40 days ago.
func unused(t *testing.T, sys *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	exec(t, sys, "UPDATE agent SET created_at = now() - interval '40 days' WHERE id = $1", id)
}

// TestCreateAgentLimit: the third agent of A is refused and leaves no row and
// no event; B, without a limit, goes on.
func TestCreateAgentLimit(t *testing.T) {
	pool, sys, a, b := twoOrgs(t)
	svc, _, _ := limitedService(t, pool, map[uuid.UUID]int64{a.OrgID: 2})
	create := func(f dbtest.Fixture, name string) error {
		_, err := svc.CreateAgent(bg, f.Principal(f.MemberID), agentic.CreateAgentInput{Name: name})
		return err
	}
	for _, name := range []string{"one", "two"} {
		require.NoError(t, create(a, name), "positive control")
	}
	assertAgentLimit(t, create(a, "three"))
	assert.Equal(t, []string{"one", "two"}, agentNames(t, sys, a.OrgID))
	assert.Len(t, events(t, sys, "agent.create"), 2)
	for _, name := range []string{"one", "two", "three"} {
		require.NoError(t, create(b, name), "the limit of A is not the one of B")
	}
}

// TestEnsureAgentLimit: at the limit a new name is refused and leaves no
// agent; an agent that exists is returned without a question for the plan.
func TestEnsureAgentLimit(t *testing.T) {
	pool, sys, a, b := twoOrgs(t)
	svc, _, _ := limitedService(t, pool, map[uuid.UUID]int64{a.OrgID: 1})
	first, err := svc.EnsureAgent(bg, a.OrgID, a.MemberID, "claude")
	require.NoError(t, err, "positive control")
	_, err = svc.EnsureAgent(bg, a.OrgID, a.MemberID, "codex")
	assertAgentLimit(t, err)
	_, err = svc.EnsureAgent(bg, a.OrgID, a.OtherMemberID, "claude")
	assertAgentLimit(t, err) // the same name of another sponsor is another agent
	assert.Equal(t, []string{"claude"}, agentNames(t, sys, a.OrgID))
	assert.Len(t, events(t, sys, "agent.create"), 1)

	lower, _, src := limitedService(t, pool, map[uuid.UUID]int64{a.OrgID: 0})
	again, err := lower.EnsureAgent(bg, a.OrgID, a.MemberID, "claude")
	require.NoError(t, err, "an existing agent over the limit")
	assert.Equal(t, first.ID, again.ID)
	run, err := lower.StartRun(bg, again, "claude-code", "", nil)
	require.NoError(t, err)
	_, err = lower.CheckRun(bg, a.OrgID, run.ID)
	require.NoError(t, err)
	assert.Zero(t, src.asked.Load(), "a run of an existing agent never waits for the source of plans")

	for _, name := range []string{"claude", "codex"} {
		_, err = svc.EnsureAgent(bg, b.OrgID, b.MemberID, name)
		require.NoError(t, err, "the limit of A is not the one of B")
	}
}

// TestUnfreezeAgentLimit: at the limit a frozen agent stays frozen unless it
// was active in the last 30 days; every other change of an agent passes.
func TestUnfreezeAgentLimit(t *testing.T) {
	pool, sys, a, b := twoOrgs(t)
	svc, _, src := limitedService(t, pool, map[uuid.UUID]int64{a.OrgID: 1})
	set := func(svc *agentic.Service, f dbtest.Fixture, id uuid.UUID, in agentic.UpdateAgentInput) error {
		in.ID = id
		_, err := svc.UpdateAgent(bg, f.Principal(f.MemberID), in)
		return err
	}
	status := func(id uuid.UUID) (s string) {
		require.NoError(t, sys.QueryRow(bg, "SELECT status FROM agent WHERE id = $1", id).Scan(&s))
		return s
	}
	freeze, unfreeze := agentic.UpdateAgentInput{Status: "frozen"}, agentic.UpdateAgentInput{Status: "active"}

	idle := dbtest.Agent(t, pool, a.OrgID, a.MemberID, "idle")
	unused(t, sys, idle)
	require.NoError(t, set(svc, a, idle, freeze))
	require.NoError(t, set(svc, a, idle, agentic.UpdateAgentInput{Limits: &agentic.Limits{MaxActions: 5}}))
	assert.Zero(t, src.asked.Load(), "a freeze never waits for the source of plans")
	require.NoError(t, set(svc, a, idle, unfreeze), "positive control: a place is left")
	require.NoError(t, set(svc, a, idle, freeze))

	busy, err := svc.EnsureAgent(bg, a.OrgID, a.MemberID, "busy")
	require.NoError(t, err)
	updates := len(events(t, sys, "agent.update"))
	assertAgentLimit(t, set(svc, a, idle, unfreeze))
	assert.Equal(t, "frozen", status(idle))
	assert.Len(t, events(t, sys, "agent.update"), updates)
	require.NoError(t, set(svc, a, idle, agentic.UpdateAgentInput{Limits: &agentic.Limits{MaxActions: 6}}))

	lower, _, _ := limitedService(t, pool, map[uuid.UUID]int64{a.OrgID: 0})
	require.NoError(t, set(lower, a, busy.ID, unfreeze), "active already: nothing new")
	require.NoError(t, set(lower, a, busy.ID, freeze))
	assertAgentLimit(t, set(lower, a, busy.ID, unfreeze))
	exec(t, sys, "INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, (now() AT TIME ZONE 'UTC')::date, 'agent', $2)", a.OrgID, busy.ID)
	require.NoError(t, set(lower, a, busy.ID, unfreeze), "it holds a place already")
	assert.Equal(t, "active", status(busy.ID))

	other := dbtest.Agent(t, pool, b.OrgID, b.MemberID, "idle")
	require.NoError(t, set(lower, b, other, freeze))
	require.NoError(t, set(lower, b, other, unfreeze), "the limit of A is not the one of B")
}

// TestAgentLimitConcurrent: while a creation that took the limit lock is
// open, every other way to an agent waits for it before it inserts, so a
// creation of the same name does not deadlock. When the first commits, it
// took the last place: the others are refused and the same name is returned.
func TestAgentLimitConcurrent(t *testing.T) {
	ensure := func(name string) func(*agentic.Service, dbtest.Fixture, uuid.UUID) (uuid.UUID, error) {
		return func(svc *agentic.Service, f dbtest.Fixture, _ uuid.UUID) (uuid.UUID, error) {
			a, err := svc.EnsureAgent(bg, f.OrgID, f.MemberID, name)
			return a.ID, err
		}
	}
	for desc, tc := range map[string]struct {
		second        func(svc *agentic.Service, f dbtest.Fixture, frozen uuid.UUID) (uuid.UUID, error)
		same, support bool // support: all agents are those of a person of support
	}{
		"ensure the same name":          {ensure("claude"), true, false},
		"ensure the same name, support": {ensure("claude"), false, true},
		"ensure another name":           {ensure("codex"), false, false},
		"create the same name": {func(svc *agentic.Service, f dbtest.Fixture, _ uuid.UUID) (uuid.UUID, error) {
			v, err := svc.CreateAgent(bg, f.Principal(f.MemberID), agentic.CreateAgentInput{Name: "claude"})
			return v.ID, err
		}, false, false},
		"unfreeze": {func(svc *agentic.Service, f dbtest.Fixture, frozen uuid.UUID) (uuid.UUID, error) {
			v, err := svc.UpdateAgent(bg, f.Principal(f.MemberID), agentic.UpdateAgentInput{ID: frozen, Status: "active"})
			return v.ID, err
		}, false, false},
	} {
		t.Run(desc, func(t *testing.T) {
			pool, sys, a, _ := twoOrgs(t)
			svc, lim, _ := limitedService(t, pool, map[uuid.UUID]int64{a.OrgID: 1})
			if tc.support {
				var request uuid.UUID
				a.MemberID, request = dbtest.NewSupport(t, pool, dbtest.Tenant{ID: a.OrgID, Name: "a"})
				dbtest.GrantSupport(t, pool, request)
			}
			frozen := dbtest.Agent(t, pool, a.OrgID, a.MemberID, "frozen")
			exec(t, sys, "UPDATE agent SET status = 'frozen' WHERE id = $1", frozen)

			org := lim.For(bg, a.OrgID)
			first, err := pool.Begin(bg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = first.Rollback(bg) })
			_, err = first.Exec(bg, "SELECT set_config('werbot.org_id', $1, true)", a.OrgID.String())
			require.NoError(t, err)
			require.NoError(t, org.Check(bg, first, sdk.LimitActiveAgents))
			type result struct {
				id  uuid.UUID
				err error
			}
			second := make(chan result, 1)
			go func() {
				id, err := tc.second(svc, a, frozen)
				second <- result{id, err}
			}()
			require.Eventually(t, func() bool {
				var waits bool
				err := sys.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
					AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waits)
				return err == nil && waits
			}, 10*time.Second, 5*time.Millisecond)
			var id uuid.UUID
			require.NoError(t, first.QueryRow(bg, "INSERT INTO agent (org_id, sponsor_user_id, name) VALUES ($1, $2, 'claude') RETURNING id",
				a.OrgID, a.MemberID).Scan(&id), "the waiting creation holds no row")
			require.NoError(t, first.Commit(bg))

			got := <-second
			switch {
			case tc.support:
				require.ErrorIs(t, got.err, apperr.ErrPermissionDenied)
			case tc.same:
				require.NoError(t, got.err, "the agent exists by now")
				assert.Equal(t, id, got.id)
			default:
				assertAgentLimit(t, got.err)
			}
			assert.Equal(t, []string{"claude", "frozen"}, agentNames(t, sys, a.OrgID))
			assert.Empty(t, events(t, sys, "agent.create"))
		})
	}
}

// TestAgentLimitPlanBeforeTransaction: the source of plans reads the pool of
// the service, which has one connection. A creation that asked for the plan
// inside its transaction would wait for itself and go on without a limit.
func TestAgentLimitPlanBeforeTransaction(t *testing.T) {
	pool, sys, a, _ := twoOrgs(t)
	frozen := dbtest.Agent(t, pool, a.OrgID, a.MemberID, "frozen")
	exec(t, sys, "UPDATE agent SET status = 'frozen' WHERE id = $1", frozen)
	cfg := pool.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	for desc, call := range map[string]func(*agentic.Service) error{
		"create": func(svc *agentic.Service) error {
			_, err := svc.CreateAgent(bg, a.Principal(a.MemberID), agentic.CreateAgentInput{Name: "one"})
			return err
		},
		"ensure": func(svc *agentic.Service) error {
			_, err := svc.EnsureAgent(bg, a.OrgID, a.MemberID, "two")
			return err
		},
		"unfreeze": func(svc *agentic.Service) error {
			_, err := svc.UpdateAgent(bg, a.Principal(a.MemberID), agentic.UpdateAgentInput{ID: frozen, Status: "active"})
			return err
		},
	} {
		t.Run(desc, func(t *testing.T) {
			svc, _, src := limitedService(t, one, map[uuid.UUID]int64{a.OrgID: 0}) // no plan cached
			src.db = one
			assertAgentLimit(t, call(svc))
			assert.Equal(t, int32(1), src.asked.Load())
		})
	}
	assert.Equal(t, []string{"frozen"}, agentNames(t, sys, a.OrgID))
}
