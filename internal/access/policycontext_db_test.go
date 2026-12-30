package access_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestPolicyContextFailureIsManual: a provider that fails, panics or gives
// a value out of range, of the wrong type or of an unknown attribute adds
// nothing: the request is created pending without risk; failures count.
func TestPolicyContextFailureIsManual(t *testing.T) {
	control := newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 10}})
	control.policy(t, "prod", access.ModeManual, control.f.ResourceID, "context.risk < 30")
	assert.Equal(t, access.StatusApproved, control.request(t, control.f.ResourceID).Status, "control")

	for _, c := range []struct {
		name    string
		pc      *testContext
		counted bool
	}{
		{"error", &testContext{name: "risk", err: errors.New("down")}, true},
		{"panic", &testContext{name: "risk", panic: true}, true},
		{"context ended", &testContext{name: "risk", attrs: map[string]any{"risk": 10}, err: context.DeadlineExceeded}, true},
		{"above 100", &testContext{name: "risk", attrs: map[string]any{"risk": 101}}, false},
		{"below 0", &testContext{name: "risk", attrs: map[string]any{"risk": -1}}, false},
		{"wrong type", &testContext{name: "risk", attrs: map[string]any{"risk": "low"}}, false},
		{"unknown attribute", &testContext{name: "risk", attrs: map[string]any{"other": 1}}, false},
	} {
		e := newCtxEnv(t, c.pc)
		e.policy(t, "prod", access.ModeManual, e.f.ResourceID, "context.risk < 30")
		a := e.request(t, e.f.ResourceID)
		assert.Equal(t, access.StatusPending, a.Status, c.name)
		assert.Nil(t, e.storedRisk(t, a.ID), c.name)
		want := 0
		if c.counted {
			want = 1
		}
		assert.Equal(t, want, e.failures["risk"], c.name)
	}
}

// TestPolicyContextConflict: a key two providers give is dropped.
func TestPolicyContextConflict(t *testing.T) {
	e := newCtxEnv(t, &testContext{name: "one", attrs: map[string]any{"risk": 10}}, &testContext{name: "two", attrs: map[string]any{"risk": 10}})
	e.policy(t, "prod", access.ModeManual, e.f.ResourceID, "context.risk < 30")
	a := e.request(t, e.f.ResourceID)
	assert.Equal(t, access.StatusPending, a.Status)
	assert.Nil(t, e.storedRisk(t, a.ID))
}

// queryCounter counts the statements of a pool.
type queryCounter struct{ n atomic.Int64 }

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (*queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestPolicyContextInactive: a provider whose license does not let it run
// is not called, and the request runs the statements of a request without
// providers: no facts, no read transaction.
func TestPolicyContextInactive(t *testing.T) {
	app, url := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	f := dbtest.Seed(t, pool)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	cfg, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	counter := &queryCounter{}
	cfg.ConnConfig.Tracer = counter
	counted, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(counted.Close)
	set := &fakeSettings{access.Settings{GrantDefaultTTL: time.Hour, GrantMaxTTL: 24 * time.Hour, RequestPendingTTL: time.Hour}}
	statements := func(active bool, pc *testContext) int64 {
		svc := access.New(counted, &dbtest.Mails{}, set, access.Config{EvalCondition: fakeEval})
		if pc != nil {
			svc.AddPolicyContext(pc, func(context.Context, uuid.UUID) bool { return active }, func() {})
		}
		counter.n.Store(0)
		a, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x"})
		require.NoError(t, err)
		assert.Nil(t, a.Risk)
		return counter.n.Load()
	}
	for range 2 { // the first two events of a person on a day cost a usage statement
		statements(false, nil)
	}
	base := statements(false, nil)
	activePC := &testContext{name: "risk", attrs: map[string]any{}}
	assert.Greater(t, statements(true, activePC), base, "control: an active provider costs the facts")
	assert.Len(t, activePC.calls(), 1)
	inactive := &testContext{name: "risk", attrs: map[string]any{"risk": 10}}
	assert.Equal(t, base, statements(false, inactive))
	assert.Empty(t, inactive.calls())
}

// TestPolicyContextCommandReuse: a reused command approval and a command a
// plan covers never call the providers; a new approval calls each once.
func TestPolicyContextCommandReuse(t *testing.T) {
	pe := newPlanEnv(t)
	pc := &testContext{name: "risk", attrs: map[string]any{"risk": 20}}
	svc := access.New(pe.app, pe.q, pe.set, access.Config{WebURL: "https://werbot.test", Plans: pe.plans, EvalCondition: fakeEval})
	svc.AddPolicyContext(pc, always, func() {})

	first, err := svc.RequestCommandApproval(bg, pe.command(pe.f.ResourceID, "systemctl restart nginx"))
	require.NoError(t, err)
	assert.Equal(t, new(20), first.Risk)
	require.Len(t, pc.calls(), 1, "a new approval")
	assert.Equal(t, first.ID, pc.calls()[0].ID)

	again, err := svc.RequestCommandApproval(bg, pe.command(pe.f.ResourceID, "systemctl restart nginx"))
	require.NoError(t, err)
	assert.Equal(t, first.ID, again.ID, "reused")
	assert.Len(t, pc.calls(), 1, "a reused approval calls no provider")

	plan := pe.approved(t, "web", "deploy")
	covered, err := svc.RequestCommandApproval(bg, pe.command(pe.f.ResourceID, "deploy"))
	require.NoError(t, err)
	assert.Equal(t, plan.ID, covered.ID, "covered by the plan")
	assert.Len(t, pc.calls(), 1, "a plan-covered command calls no provider")
}

// TestApprovalRiskImmutable: deciding, expiring and explaining leave the
// stored risk as it was, and no query but CreateApproval writes it.
func TestApprovalRiskImmutable(t *testing.T) {
	e := newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 33}})
	e.policy(t, "prod", access.ModeManual, e.f.ResourceID, "")
	approved, denied, expired := e.request(t, e.f.ResourceID), e.request(t, e.f.ResourceID), e.request(t, e.f.ResourceID)
	_, err := e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), approved.ID, true, "")
	require.NoError(t, err)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), denied.ID, false, "")
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, "UPDATE approval SET expires_at = now() - interval '1 second' WHERE id = $1", expired.ID)
	require.NoError(t, err)
	n, err := e.svc.Expire(bg)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	for _, a := range []access.Approval{approved, denied, expired} {
		assert.Equal(t, new(33), e.storedRisk(t, a.ID))
	}

	x := newExplainEnv(t)
	a := x.ask(t, "systemctl restart nginx")
	_, err = x.pool.Exec(bg, "UPDATE approval SET risk = 44 WHERE id = $1", a.ID) // the setup: no core path sets it later
	require.NoError(t, err)
	_, err = x.explain(a.ID)
	require.NoError(t, err)
	assert.NotNil(t, x.stored(t, a.ID), "control: the explanation was stored")
	var risk int
	require.NoError(t, x.pool.QueryRow(bg, "SELECT risk FROM approval WHERE id = $1", a.ID).Scan(&risk))
	assert.Equal(t, 44, risk)

	queries := os.DirFS("queries")
	files, err := fs.Glob(queries, "*.sql")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		b, err := fs.ReadFile(queries, file)
		require.NoError(t, err)
		for _, q := range strings.Split(string(b), "-- name: ") {
			if strings.Contains(q, "risk") {
				assert.True(t, strings.HasPrefix(q, "CreateApproval "), "%s: only CreateApproval names risk:\n%s", file, q)
			}
		}
	}
}
