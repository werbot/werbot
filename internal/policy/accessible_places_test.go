package policy

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// A list stops at the next resource when its caller is gone or out of time.
func TestListStopsWithTheCaller(t *testing.T) {
	e := setup(t)
	v := view{snap: Snapshot{OrgID: e.org}}
	for range 5 {
		v.snap.Resources = append(v.snap.Resources, SnapshotResource{ID: uuid.New(), Type: "ssh"})
	}
	seen := 0
	require.NoError(t, e.svc.eachResource(e.ctx, v, func(check) { seen++ }))
	require.Equal(t, 5, seen, "control")
	for name, custom := range map[string][]SnapshotCustomPolicy{"without custom policies": nil, "with one": {{ID: uuid.New(), Cedar: forbidAll}}} {
		v.snap.CustomPolicies = custom
		ctx, cancel := context.WithCancel(e.ctx)
		seen = 0
		err := e.svc.eachResource(ctx, v, func(check) {
			if seen++; seen == 2 {
				cancel()
			}
		})
		require.ErrorIs(t, err, context.Canceled, name)
		assert.Equal(t, 2, seen, name)
	}
	ctx, cancel := context.WithTimeout(e.ctx, time.Millisecond)
	defer cancel()
	<-ctx.Done()
	require.ErrorIs(t, e.svc.eachResource(ctx, v, func(check) { t.Error("evaluated") }), context.DeadlineExceeded)
}

// Lists of organizations with custom policies run on the listPlaces, one for each
// organization: one organization does not make another wait, and without custom
// policies nobody does.
func TestListPlaces(t *testing.T) {
	require.True(t, listPlaces.Run(t.Context(), "a", func() {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		assert.False(t, listPlaces.Run(ctx, "a", func() {}), "one for each organization")
		assert.True(t, listPlaces.Run(t.Context(), "b", func() {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			assert.False(t, listPlaces.Run(ctx, "c", func() {}), "two in all")
		}))
	}))

	e, a1 := agentSetup(t)
	orgB := dbtest.Org(t, e.pool)
	ownerB := dbtest.User(t, e.pool, orgB, "owner")
	resA, resB := e.resource(t, e.org), e.resource(t, orgB)
	e.bind(e.org, e.owner, resA)
	e.bind(orgB, ownerB, resB)
	list := func(org, user uuid.UUID, wait time.Duration) ([]uuid.UUID, error) {
		ctx, cancel := context.WithTimeout(e.ctx, wait)
		defer cancel()
		return e.svc.AccessibleResources(ctx, org, user, ip10, time.Time{})
	}
	custom := func(org uuid.UUID) {
		_, err := e.sys.Exec(e.ctx, "INSERT INTO custom_policy (org_id, name, cedar) VALUES ($1, 'x', $2)", org, usualCedar)
		require.NoError(t, err)
	}

	require.True(t, listPlaces.Run(t.Context(), e.org.String(), func() { // A is at its bound
		got, err := list(e.org, e.owner, 10*time.Second)
		require.NoError(t, err, "A without custom policies")
		assert.Equal(t, []uuid.UUID{resA}, got)
		custom(e.org)
		custom(orgB)
		got, err = list(orgB, ownerB, 10*time.Second)
		require.NoError(t, err, "B does not wait for A")
		assert.Equal(t, []uuid.UUID{resB}, got)
		_, err = list(e.org, e.owner, time.Second)
		require.ErrorIs(t, err, context.DeadlineExceeded, "A waits for itself")
	}))
	got, err := list(e.org, e.owner, 10*time.Second)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{resA}, got, "the place is free again")
	agent, err := e.svc.AgentResources(e.ctx, e.org, a1, ip10, time.Time{})
	require.NoError(t, err)
	assert.Contains(t, agent, resA)
}

// noPlaces takes all listPlaces away for the test.
func noPlaces(t *testing.T) {
	t.Helper()
	old, oldWait := listPlaces, listWait
	listPlaces, listWait = sqlclass.NewQueue(0, 1), 50*time.Millisecond
	t.Cleanup(func() { listPlaces, listWait = old, oldWait })
}

// Who found no place in time is told to try again.
func TestListBusy(t *testing.T) {
	noPlaces(t)
	e := setup(t)
	typ, _ := connector.Lookup("ssh")
	v := view{snap: Snapshot{OrgID: e.org, Resources: []SnapshotResource{{ID: uuid.New(), Type: typ.Name}}, CustomPolicies: []SnapshotCustomPolicy{{ID: uuid.New(), Cedar: forbidAll}}}}
	err := e.svc.eachResource(e.ctx, v, func(check) { t.Error("evaluated") })
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.EqualError(t, err, "busy, try again later: unavailable")
}

// Every decision of the server on a command takes a place too when the organization has
// custom policies, and none begins once its caller is gone.
func TestDecisionsTakePlaces(t *testing.T) {
	e, a1 := agentSetup(t)
	r, db := e.resource(t, e.org), e.dbResource(t, e.org, true)
	e.bind(e.org, e.owner, r)
	e.bind(e.org, e.owner, db)
	ways := map[string]func(context.Context) error{
		"command": func(ctx context.Context) error {
			_, err := e.svc.TestCommand(ctx, e.org, e.owner, r, "ls", "", ip10, time.Time{})
			return err
		},
		"query": func(ctx context.Context) error {
			_, err := e.svc.TestCommand(ctx, e.org, e.owner, db, "SELECT 1", "", ip10, time.Time{})
			return err
		},
		"batch": func(ctx context.Context) error {
			_, err := e.svc.AuthorizeBatch(ctx, e.org, []Request{{UserID: e.owner, ResourceID: r, Action: "ssh.connect", IP: ip10}})
			return err
		},
	}
	pol, err := e.svc.AgentPolicy(e.ctx, e.org, a1, ip10, time.Time{})
	require.NoError(t, err)
	eval, err := e.svc.Evaluator(e.ctx, e.org, nil)
	require.NoError(t, err)
	step := func(ctx context.Context) error { _, err := pol.TestCommand(ctx, r, "ls"); return err }
	recorded := func(ctx context.Context) error {
		_, err := eval.Decide(ctx, EvalRequest{UserID: e.owner, ResourceID: r, Op: OpExec, Kind: "exec", Command: "ls", IP: ip10})
		return err
	}
	gone, cancel := context.WithCancel(e.ctx)
	cancel()
	noPlaces(t)
	for name, way := range ways {
		require.NoError(t, way(e.ctx), "%s without custom policies", name)
	}
	require.NoError(t, step(e.ctx))
	require.ErrorIs(t, step(gone), context.Canceled)
	require.NoError(t, recorded(e.ctx))
	require.ErrorIs(t, recorded(gone), context.Canceled)

	_, err = e.sys.Exec(e.ctx, "INSERT INTO custom_policy (org_id, name, cedar) VALUES ($1, 'x', $2)", e.org, usualCedar)
	require.NoError(t, err)
	pol, err = e.svc.AgentPolicy(e.ctx, e.org, a1, ip10, time.Time{})
	require.NoError(t, err)
	ways["step"] = step
	for name, way := range ways {
		require.EqualError(t, way(e.ctx), "busy, try again later: unavailable", name)
	}
	assert.True(t, pol.Reaches(r), "one connect decision, which a session waits for, needs none")
}
