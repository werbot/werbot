package modules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// TestCleanupWorkerWithoutPlan: for an organization whose plan lacks the
// module the job of a cleanup worker runs and one of a normal worker waits;
// no job runs for another organization.
func TestCleanupWorkerWithoutPlan(t *testing.T) {
	e := startPlanJobs(t, grants{sdk.FeatureSAML: full, sdk.FeatureLDAP: full})
	require.Eventually(t, func() bool { return len(e.done()) == 1 }, 15*time.Second, 50*time.Millisecond, "the periodic job")

	e.waitState(t, e.insert(t, e.b), "scheduled")
	require.Equal(t, []string{""}, e.done(), "control: the normal worker waits for the plan")

	e.waitState(t, e.insertKind(t, "bg.clean", e.b), "completed")
	assert.Equal(t, []string{"", e.b.String()}, e.done(), "B once, A not")

	e.waitState(t, e.insertKind(t, "bg.clean", e.a), "completed")
	assert.Equal(t, []string{"", e.b.String(), e.a.String()}, e.done(), "with the function it runs as well")
}

// TestCleanupWorkerGrants: the license of the installation alone decides about
// the job of a cleanup worker, and the job runs in its own organization. The
// normal worker of the same module shows what the plan does to it.
func TestCleanupWorkerGrants(t *testing.T) {
	active, frozen, frozenLacks, lacks := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{
		active:      planOf(sdk.FeatureSAML),
		frozen:      {Features: []sdk.Feature{sdk.FeatureSAML}, State: sdk.PlanFrozen},
		frozenLacks: {State: sdk.PlanFrozen},
	})
	unknown, src := planned(t, nil)
	src.err = errors.New("plans unreachable")
	licensed, expired := grants{sdk.FeatureSAML: full}, grants{sdk.FeatureSAML: enforced}
	for _, c := range []struct {
		desc            string
		g               grants
		plans           *limits.Plans
		org             uuid.UUID
		normal, cleanup time.Duration // the wait of the job; 0: it runs
	}{
		{"active", licensed, plans, active, 0, 0},
		{"frozen plan", licensed, plans, frozen, 0, 0},
		{"frozen plan without the function", licensed, plans, frozenLacks, noPlanSnooze, 0},
		{"not in the plan", licensed, plans, lacks, noPlanSnooze, 0},
		{"unknown plan", licensed, unknown, active, 0, 0},
		{"expired license, not in the plan", expired, plans, lacks, noPlanSnooze, 0},
		{"no license", grants{}, plans, active, time.Minute, time.Minute},
		{"no license, not in the plan", grants{}, plans, lacks, time.Minute, time.Minute},
		{"license without the function", grants{sdk.FeatureLDAP: full}, plans, lacks, time.Minute, time.Minute},
	} {
		h := planHost(c.g, c.plans, samlModule(&calls{}))
		for _, cleanup := range []bool{false, true} {
			want := c.normal
			if cleanup {
				want = c.cleanup
			}
			var ranFor []uuid.UUID
			w := &moduleWorker{m: h.mods[0], cleanup: cleanup, fn: func(ctx context.Context, _ json.RawMessage) error {
				org, _ := tenancy.OrgFrom(ctx)
				ranFor = append(ranFor, org)
				return nil
			}}
			err := w.Work(tenancy.WithOrg(t.Context(), c.org), &river.Job[moduleArgs]{})
			if want == 0 {
				assert.NoError(t, err, "%s, cleanup %t", c.desc, cleanup)
				assert.Equal(t, []uuid.UUID{c.org}, ranFor, "%s, cleanup %t", c.desc, cleanup)
				continue
			}
			assert.Empty(t, ranFor, "%s, cleanup %t", c.desc, cleanup)
			snooze, ok := errors.AsType[*river.JobSnoozeError](err)
			if assert.True(t, ok, "%s, cleanup %t", c.desc, cleanup) {
				assert.Equal(t, want, snooze.Duration, "%s, cleanup %t", c.desc, cleanup)
			}
		}
	}
}

// TestAddCleanupWorkerChecks: a cleanup worker is registered under the rules
// of AddWorker, and one kind has one worker of either sort.
func TestAddCleanupWorkerChecks(t *testing.T) {
	noop := func(context.Context, json.RawMessage) error { return nil }
	initWith := func(register func(sdk.Jobs)) error {
		mod := sdk.Module{Name: "bg", Init: func(_ context.Context, h sdk.Host) error { register(h.Jobs()); return nil }}
		return planHost(grants{}, nil, mod).Init(t.Context(), http.NewServeMux(), river.NewWorkers())
	}
	require.NoError(t, initWith(func(j sdk.Jobs) { j.AddWorker("bg.x", noop); j.AddCleanupWorker("bg.y", noop) }), "control")
	assert.PanicsWithValue(t, `sdk: job kind "other.x" must start with "bg."`, func() {
		_ = initWith(func(j sdk.Jobs) { j.AddCleanupWorker("other.x", noop) })
	})
	assert.PanicsWithValue(t, `sdk: nil worker for job kind "bg.x"`, func() {
		_ = initWith(func(j sdk.Jobs) { j.AddCleanupWorker("bg.x", nil) })
	})
	assert.ErrorContains(t, initWith(func(j sdk.Jobs) { j.AddWorker("bg.x", noop); j.AddCleanupWorker("bg.x", noop) }), `job kind "bg.x"`)
}
