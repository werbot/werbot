package limits

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

var errSource = errors.New("source down")

// source is a plan source of a test: it answers from plans, or with err, and
// counts its calls per organization.
type source struct {
	mu    sync.Mutex
	plans map[uuid.UUID]sdk.Plan
	err   error
	calls map[uuid.UUID]int
}

func newSource() *source {
	return &source{plans: map[uuid.UUID]sdk.Plan{}, calls: map[uuid.UUID]int{}}
}

func (s *source) Plan(_ context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[orgID]++
	return s.plans[orgID], s.err
}

func (s *source) set(orgID uuid.UUID, plan sdk.Plan) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plans[orgID] = plan
}

func (s *source) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *source) count(orgID uuid.UUID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[orgID]
}

// sourceFunc is a plan source made of one function.
type sourceFunc func(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error)

func (f sourceFunc) Plan(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	return f(ctx, orgID)
}

// logBuffer collects log lines of several goroutines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) count(text string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.buf.String(), text)
}

func newPlans(t *testing.T, src sdk.OrgPlans) (*Plans, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	p := NewPlans(slog.New(slog.NewTextHandler(logs, nil)))
	if src != nil {
		require.NoError(t, p.SetSource(src))
	}
	return p, logs
}

// name is the name of the plan p answers for orgID, "?" for an unknown plan.
func name(t *testing.T, p *Plans, orgID uuid.UUID) string {
	t.Helper()
	plan, known := p.Get(t.Context(), orgID)
	if !known {
		assert.Equal(t, sdk.Plan{}, plan)
		return "?"
	}
	return plan.Name
}

// TestPlansCache: the source is asked once, and again after an invalidation;
// while it fails the last known plan applies, with none the plan is unknown.
func TestPlansCache(t *testing.T) {
	a, b, src := uuid.New(), uuid.New(), newSource()
	src.set(a, sdk.Plan{Name: "one"})
	src.set(b, sdk.Plan{Name: "b"})
	p, logs := newPlans(t, src)
	assert.Equal(t, "one", name(t, p, a))
	src.set(a, sdk.Plan{Name: "two"})
	assert.Equal(t, "one", name(t, p, a))
	assert.Equal(t, 1, src.count(a))
	p.Invalidate(a)
	assert.Equal(t, "two", name(t, p, a))
	assert.Equal(t, 2, src.count(a))

	src.fail(errSource)
	p.Invalidate(a)
	assert.Equal(t, "two", name(t, p, a), "the last known plan")
	assert.Equal(t, "?", name(t, p, b), "nothing is known")
	assert.Equal(t, 1, logs.count(`msg="org plan unavailable" org_id=`+a.String()))
	assert.Equal(t, 1, logs.count(`msg="org plan unavailable" org_id=`+b.String()))

	src.fail(nil)
	src.set(a, sdk.Plan{Name: "three"})
	p.InvalidateAll()
	assert.Equal(t, "three", name(t, p, a))
	assert.Equal(t, "b", name(t, p, b))
	assert.Equal(t, 4, src.count(a))
	assert.Equal(t, 2, src.count(b))
}

func TestPlansSource(t *testing.T) {
	a, src := uuid.New(), newSource()
	src.set(a, sdk.Plan{Name: "a"})
	p, _ := newPlans(t, nil)
	plan, known := p.Get(t.Context(), a)
	assert.True(t, known)
	assert.Equal(t, defaultPlan(), plan)
	assert.Equal(t, sdk.Plan{Features: sdk.Features(), State: sdk.PlanActive}, plan)

	assert.False(t, p.HasSource())
	require.NoError(t, p.SetSource(src))
	assert.True(t, p.HasSource())
	require.ErrorIs(t, p.SetSource(newSource()), errPlansRegistered)
	assert.Equal(t, "a", name(t, p, a), "the first source stays")
}

// TestPlansAddSource: the source of a module answers unless SetSource gave one
// before; each of the two takes only one.
func TestPlansAddSource(t *testing.T) {
	org := uuid.New()
	named := func(name string) sdk.OrgPlans {
		return sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) { return sdk.Plan{Name: name}, nil })
	}
	for want, set := range map[string]sdk.OrgPlans{"module": nil, "set": named("set")} {
		p, _ := newPlans(t, set)
		require.NoError(t, p.AddSource(named("module")), want)
		assert.True(t, p.HasSource())
		assert.Equal(t, want, name(t, p, org))
		require.ErrorIs(t, p.AddSource(named("second")), errPlansRegistered, want)
		require.ErrorIs(t, p.SetSource(named("late")), errPlansRegistered, want)
		p.InvalidateAll()
		assert.Equal(t, want, name(t, p, org), "a refused source changes nothing")
	}
}

// TestPlansKeyedByOrg: each organization gets its own plan, and an
// invalidation of one leaves the other cached.
func TestPlansKeyedByOrg(t *testing.T) {
	a, b, src := uuid.New(), uuid.New(), newSource()
	src.set(a, sdk.Plan{Features: []sdk.Feature{sdk.FeatureSAML}})
	src.set(b, sdk.Plan{Features: []sdk.Feature{}})
	p, _ := newPlans(t, src)
	check := func() {
		t.Helper()
		planA, _ := p.Get(t.Context(), a)
		planB, _ := p.Get(t.Context(), b)
		assert.Equal(t, []sdk.Feature{sdk.FeatureSAML}, planA.Features)
		assert.Empty(t, planB.Features)
	}
	check()
	p.Invalidate(a)
	check()
	assert.Equal(t, 2, src.count(a))
	assert.Equal(t, 1, src.count(b))

	src.fail(errSource)
	p.InvalidateAll()
	check()
}

func TestPlanDefaults(t *testing.T) {
	a, src := uuid.New(), newSource()
	p, _ := newPlans(t, src)
	plan, known := p.Get(t.Context(), a)
	assert.True(t, known)
	assert.Equal(t, sdk.PlanActive, plan.State)
	assert.Empty(t, plan.Features, "no feature, not every one")

	src.set(a, sdk.Plan{State: sdk.PlanFrozen})
	p.Invalidate(a)
	plan, _ = p.Get(t.Context(), a)
	assert.Equal(t, sdk.PlanFrozen, plan.State)
}

// TestPlansCopy: a source that changes its plan afterwards does not change
// the cached one.
func TestPlansCopy(t *testing.T) {
	a, src := uuid.New(), newSource()
	mine := sdk.Plan{Features: []sdk.Feature{sdk.FeatureSAML}, Limits: map[sdk.Limit]int64{sdk.LimitActiveHumans: 5}}
	src.set(a, mine)
	p, _ := newPlans(t, src)
	_, _ = p.Get(t.Context(), a)
	mine.Features[0] = sdk.FeatureLDAP
	mine.Limits[sdk.LimitActiveHumans] = 50
	plan, _ := p.Get(t.Context(), a)
	assert.Equal(t, []sdk.Feature{sdk.FeatureSAML}, plan.Features)
	assert.Equal(t, int64(5), plan.Limits[sdk.LimitActiveHumans])
}

// TestPlansFailureLog: a failure of the source, a panic included, leaves the
// plan unknown. The log names the organization and the kind of the failure,
// never the text of the source.
func TestPlansFailureLog(t *testing.T) {
	const secret = "password=s3cret"
	for cause, src := range map[string]sourceFunc{
		"error": func(context.Context, uuid.UUID) (sdk.Plan, error) { return sdk.Plan{}, errors.New(secret) },
		"timeout": func(context.Context, uuid.UUID) (sdk.Plan, error) {
			return sdk.Plan{}, fmt.Errorf("%s: %w", secret, context.DeadlineExceeded)
		},
		"panic": func(context.Context, uuid.UUID) (sdk.Plan, error) { panic(secret) },
	} {
		t.Run(cause, func(t *testing.T) {
			a := uuid.New()
			p, logs := newPlans(t, src)
			assert.Equal(t, "?", name(t, p, a))
			assert.Equal(t, 1, logs.count(`msg="org plan unavailable" org_id=`+a.String()+" cause="+cause+"\n"))
			assert.Zero(t, logs.count("s3cret"))
		})
	}
}

// TestPlansCachedNoAlloc: a cached plan, or none registered, costs no
// allocation: grants are asked on hot paths.
func TestPlansCachedNoAlloc(t *testing.T) {
	a := uuid.New()
	cached, _ := newPlans(t, newSource())
	_, _ = cached.Get(t.Context(), a)
	open, _ := newPlans(t, nil)
	for desc, p := range map[string]*Plans{"cached": cached, "no source": open} {
		assert.Zero(t, testing.AllocsPerRun(100, func() { _, _ = p.Get(t.Context(), a) }), desc)
	}
}

// TestPlansKnownOnly: under KnownOnly the source is never asked; the last known plan
// applies, also an outdated one, and none is known before somebody has asked.
func TestPlansKnownOnly(t *testing.T) {
	a, src := uuid.New(), newSource()
	src.set(a, sdk.Plan{Name: "one"})
	p, _ := newPlans(t, src)
	held := KnownOnly(t.Context())
	_, known := p.Get(held, a)
	assert.False(t, known)
	assert.Zero(t, src.count(a))

	assert.Equal(t, "one", name(t, p, a))
	src.set(a, sdk.Plan{Name: "two"})
	p.Invalidate(a)
	plan, known := p.Get(held, a)
	assert.True(t, known)
	assert.Equal(t, "one", plan.Name)
	assert.Equal(t, 1, src.count(a))
	assert.Equal(t, "two", name(t, p, a), "control: without it the source is asked")

	open, _ := newPlans(t, nil)
	plan, known = open.Get(held, a)
	assert.True(t, known)
	assert.Equal(t, defaultPlan(), plan)
}
