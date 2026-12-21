package limits

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/sdk"
)

// TestPlansInvalidateDuringLoad: an invalidation wins over a load that was
// already running. Who asks after it gets the new plan and nobody keeps the
// old one; the source is still asked by one call at a time.
func TestPlansInvalidateDuringLoad(t *testing.T) {
	for desc, invalidate := range map[string]func(*Plans, uuid.UUID){
		"one": func(p *Plans, a uuid.UUID) { p.Invalidate(a) },
		"all": func(p *Plans, _ uuid.UUID) { p.InvalidateAll() },
	} {
		t.Run(desc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, calls, running := uuid.New(), 0, atomic.Int32{}
				current, release := "old", make(chan struct{})
				p, _ := newPlans(t, sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
					assert.Equal(t, int32(1), running.Add(1), "one call at a time")
					defer running.Add(-1)
					calls++
					plan := sdk.Plan{Name: current}
					<-release
					return plan, nil
				}))
				var first, second string
				go func() { first = name(t, p, a) }()
				synctest.Wait() // the source read the old plan and has not answered
				current = "new"
				invalidate(p, a)
				go func() { second = name(t, p, a) }()
				synctest.Wait()
				close(release)
				synctest.Wait()
				assert.Contains(t, []string{"old", "new"}, first)
				assert.Equal(t, "new", second, "asked after the invalidation")
				assert.Equal(t, "new", name(t, p, a))
				assert.Equal(t, 2, calls)
			})
		})
	}
}

// TestPlansInvalidateDuringFailure: an error a load brings after an
// invalidation is not remembered.
func TestPlansInvalidateDuringFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, calls, release := uuid.New(), 0, make(chan struct{})
		p, _ := newPlans(t, sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
			calls++
			if calls == 1 {
				<-release
				return sdk.Plan{}, errSource
			}
			return sdk.Plan{Name: "new"}, nil
		}))
		go p.Get(t.Context(), a)
		synctest.Wait()
		p.Invalidate(a)
		close(release)
		synctest.Wait()
		assert.Equal(t, "new", name(t, p, a))
	})
}

// TestPlansSourceTimeout: a source that hangs holds up nobody for more than
// 2 s, whether or not it heeds its context; the last known plan applies. The
// late answer of an abandoned call still counts.
func TestPlansSourceTimeout(t *testing.T) {
	for desc, heeds := range map[string]bool{"source heeds the context": true, "source ignores the context": false} {
		t.Run(desc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b, hang, release := uuid.New(), uuid.New(), false, make(chan struct{})
				p, logs := newPlans(t, sourceFunc(func(ctx context.Context, _ uuid.UUID) (sdk.Plan, error) {
					if !hang {
						return sdk.Plan{Name: "known"}, nil
					}
					done := ctx.Done()
					if !heeds {
						done = nil
					}
					select {
					case <-done:
						return sdk.Plan{}, ctx.Err()
					case <-release:
						return sdk.Plan{Name: "late"}, nil
					}
				}))
				assert.Equal(t, "known", name(t, p, a))
				hang = true
				p.Invalidate(a)
				for org, want := range map[uuid.UUID]string{a: "known", b: "?"} {
					start := time.Now()
					assert.Equal(t, want, name(t, p, org))
					assert.Equal(t, 2*time.Second, time.Since(start))
					assert.Equal(t, want, name(t, p, org))
					assert.Equal(t, 2*time.Second, time.Since(start), "the failure is remembered")
					synctest.Wait() // the abandoned load may be the one that warns
					assert.Equal(t, 1, logs.count(`msg="org plan unavailable" org_id=`+org.String()))
				}
				time.Sleep(6 * time.Second)
				start := time.Now()
				assert.Equal(t, "known", name(t, p, a))
				assert.Equal(t, 2*time.Second, time.Since(start), "still hanging")
				assert.Equal(t, "known", name(t, p, a))
				assert.Equal(t, 2*time.Second, time.Since(start))
				close(release)
				synctest.Wait()
				if !heeds {
					assert.Equal(t, "late", name(t, p, a))
					assert.Equal(t, "late", name(t, p, b))
				}
			})
		})
	}
}

// TestPlansErrorBackoff: after an error the source is left alone for 5 s,
// unless an invalidation comes first.
func TestPlansErrorBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, src := uuid.New(), newSource()
		src.fail(errSource)
		p, logs := newPlans(t, src)
		for range 100 {
			assert.Equal(t, "?", name(t, p, a))
			time.Sleep(49 * time.Millisecond)
		}
		assert.Equal(t, 1, src.count(a))
		assert.Equal(t, 1, logs.count("org plan unavailable"))
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, "?", name(t, p, a))
		assert.Equal(t, 2, src.count(a))

		src.fail(nil)
		src.set(a, sdk.Plan{Name: "back"})
		assert.Equal(t, "?", name(t, p, a), "the error is remembered")
		p.Invalidate(a)
		assert.Equal(t, "back", name(t, p, a))
	})
}

// TestPlansOneLoad: callers that ask at the same time share one call of the
// source. One that gives up stops waiting at once; the load goes on for the
// others and its end is no failure of the source.
func TestPlansOneLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := uuid.New()
		var calls, answered, gaveUp atomic.Int32
		release := make(chan struct{})
		p, logs := newPlans(t, sourceFunc(func(ctx context.Context, _ uuid.UUID) (sdk.Plan, error) {
			calls.Add(1)
			select {
			case <-ctx.Done():
				return sdk.Plan{}, ctx.Err()
			case <-release:
				return sdk.Plan{Name: "a"}, nil
			}
		}))
		get := func(ctx context.Context) {
			if plan, known := p.Get(ctx, a); known && plan.Name == "a" {
				answered.Add(1)
			} else {
				gaveUp.Add(1)
			}
		}
		first, cancel := context.WithCancel(t.Context())
		go get(first)
		synctest.Wait()
		for range 49 {
			go get(t.Context())
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		assert.Equal(t, int32(1), gaveUp.Load(), "without waiting for the source")
		assert.Zero(t, answered.Load())
		close(release)
		synctest.Wait()
		assert.Equal(t, int32(49), answered.Load())
		assert.Equal(t, int32(1), calls.Load())
		assert.Zero(t, logs.count("org plan unavailable"))
	})
}

// TestPlansCanceledCaller: a caller whose context has ended does not wait,
// and the next one waits for the load it left behind: nothing is remembered
// as a failure.
func TestPlansCanceledCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, calls := uuid.New(), 0
		p, logs := newPlans(t, sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
			calls++
			time.Sleep(time.Second)
			return sdk.Plan{Name: "a"}, nil
		}))
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		start := time.Now()
		_, known := p.Get(canceled, a)
		assert.False(t, known)
		assert.Zero(t, time.Since(start))
		assert.Equal(t, "a", name(t, p, a))
		assert.Equal(t, time.Second, time.Since(start))
		assert.Equal(t, 1, calls)
		assert.Zero(t, logs.count("org plan unavailable"))
	})
}

// TestPlansSourceHangsCallersGiveUp: a source that never returns is noted as
// failed also when every caller gives up before the 2 s: from then on nobody
// waits for 5 s, and there is one warning.
func TestPlansSourceHangsCallersGiveUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, release := uuid.New(), make(chan struct{})
		defer close(release)
		p, logs := newPlans(t, sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
			<-release
			return sdk.Plan{}, nil
		}))
		get := func() time.Duration {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			start := time.Now()
			_, known := p.Get(ctx, a)
			assert.False(t, known)
			return time.Since(start)
		}
		assert.Equal(t, time.Second, get())
		assert.Equal(t, time.Second, get())
		synctest.Wait()
		assert.Zero(t, logs.count("org plan unavailable"), "a caller that gives up is no failure of the source")
		assert.Equal(t, time.Second, get())
		synctest.Wait() // the load of the second caller has waited 2 s
		for range 60 {
			assert.Zero(t, get())
		}
		assert.Equal(t, 1, logs.count("org plan unavailable"))
		time.Sleep(5 * time.Second)
		assert.Equal(t, time.Second, get(), "the memory has ended")
	})
}
