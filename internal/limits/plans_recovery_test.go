package limits

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/sdk"
)

// reports collects the organizations reported by OnRecovery. As a rebuilt
// snapshot does, it asks for the plan of each at once.
type reports struct {
	mu   sync.Mutex
	orgs []uuid.UUID
}

func reported(t *testing.T, p *Plans) *reports {
	t.Helper()
	r := &reports{}
	p.OnRecovery(func(org uuid.UUID) {
		p.Get(t.Context(), org)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.orgs = append(r.orgs, org)
	})
	return r
}

// got waits until nothing runs any more and returns the reports so far.
func (r *reports) got() []uuid.UUID {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.orgs)
}

// TestPlansReportRecovery: the first load that succeeds after failed ones
// reports its organization once, whatever the failure and whether or not a
// plan was known. A load without a failure before it reports nothing.
func TestPlansReportRecovery(t *testing.T) {
	failures := map[string]func(ctx context.Context) (sdk.Plan, error){
		"error":   func(context.Context) (sdk.Plan, error) { return sdk.Plan{}, errSource },
		"panic":   func(context.Context) (sdk.Plan, error) { panic("source") },
		"timeout": func(ctx context.Context) (sdk.Plan, error) { <-ctx.Done(); return sdk.Plan{}, ctx.Err() },
	}
	for desc, failure := range failures {
		for _, known := range []bool{true, false} {
			t.Run(desc+map[bool]string{true: ", known plan", false: ", no known plan"}[known], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a, b, up, src := uuid.New(), uuid.New(), true, newSource()
					src.set(a, sdk.Plan{Name: "old"})
					src.set(b, sdk.Plan{Name: "b"})
					p, _ := newPlans(t, sourceFunc(func(ctx context.Context, org uuid.UUID) (sdk.Plan, error) {
						if org == a && !up {
							return failure(ctx)
						}
						return src.Plan(ctx, org)
					}))
					r := reported(t, p)
					before := "?"
					if known {
						before = "old"
						assert.Equal(t, before, name(t, p, a))
					}
					assert.Equal(t, "b", name(t, p, b))
					up = false
					p.InvalidateAll()
					for range 2 { // two failed loads
						assert.Equal(t, before, name(t, p, a))
						assert.Equal(t, before, name(t, p, a))
						assert.Equal(t, "b", name(t, p, b))
						time.Sleep(6 * time.Second)
					}
					assert.Empty(t, r.got(), "nothing succeeded after a failure")

					src.set(a, sdk.Plan{Name: "new"})
					up = true
					var asking sync.WaitGroup
					for range 20 {
						asking.Go(func() { assert.Equal(t, "new", name(t, p, a)) })
					}
					asking.Wait()
					assert.Equal(t, []uuid.UUID{a}, r.got())
					calls := src.count(a)
					time.Sleep(time.Minute)
					assert.Equal(t, "new", name(t, p, a))
					assert.Equal(t, calls, src.count(a), "the report found a fresh plan: no loop")
					p.InvalidateAll()
					assert.Equal(t, "new", name(t, p, a))
					assert.Equal(t, []uuid.UUID{a}, r.got(), "no failure since the last success")
				})
			})
		}
	}
}

// TestPlansReportAfterInvalidation: an invalidation lets the source be asked
// at once, but it does not hide that callers saw it fail.
func TestPlansReportAfterInvalidation(t *testing.T) {
	t.Run("after the failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, src := uuid.New(), newSource()
			p, _ := newPlans(t, src)
			r := reported(t, p)
			src.fail(errSource)
			assert.Equal(t, "?", name(t, p, a))
			src.fail(nil)
			p.Invalidate(a)
			assert.Empty(t, r.got())
			assert.Empty(t, name(t, p, a))
			assert.Equal(t, []uuid.UUID{a}, r.got())
		})
	})
	t.Run("during the failing load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, calls, release := uuid.New(), 0, make(chan struct{})
			p, _ := newPlans(t, sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
				if calls++; calls == 1 {
					<-release
					return sdk.Plan{}, errSource
				}
				return sdk.Plan{Name: "new"}, nil
			}))
			r := reported(t, p)
			go p.Get(t.Context(), a)
			synctest.Wait()
			p.Invalidate(a)
			close(release)
			assert.Empty(t, r.got())
			assert.Equal(t, "new", name(t, p, a))
			assert.Equal(t, []uuid.UUID{a}, r.got())
		})
	})
	t.Run("during the load that recovers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, calls, release := uuid.New(), 0, make(chan struct{})
			p, _ := newPlans(t, sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
				switch calls++; calls {
				case 1:
					return sdk.Plan{}, errSource
				case 2:
					<-release
					return sdk.Plan{Name: "overtaken"}, nil
				}
				return sdk.Plan{Name: "new"}, nil
			}))
			r := reported(t, p)
			assert.Equal(t, "?", name(t, p, a))
			p.Invalidate(a)
			go p.Get(t.Context(), a)
			synctest.Wait()
			p.Invalidate(a)
			assert.Empty(t, r.got())
			close(release)
			assert.Equal(t, []uuid.UUID{a}, r.got(), "the overtaken answer ends the failure")
			assert.Equal(t, "new", name(t, p, a))
			assert.Equal(t, []uuid.UUID{a}, r.got())
		})
	})
}

// TestPlansReportLateAnswer: callers were told that the plan is unknown after
// 2 s; the answer that comes later is reported without another question.
func TestPlansReportLateAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, release := uuid.New(), make(chan struct{})
		p, _ := newPlans(t, sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
			<-release
			return sdk.Plan{Name: "late"}, nil
		}))
		r := reported(t, p)
		assert.Equal(t, "?", name(t, p, a))
		assert.Empty(t, r.got())
		close(release)
		assert.Equal(t, []uuid.UUID{a}, r.got())
		assert.Equal(t, "late", name(t, p, a))
	})
}

// TestPlansReportHoldsUpNobody: a report that panics or never returns costs
// the callers of Get and the cache nothing.
func TestPlansReportHoldsUpNobody(t *testing.T) {
	for desc, stuck := range map[string]bool{"panics": false, "hangs": true} {
		t.Run(desc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b, src, release := uuid.New(), uuid.New(), newSource(), make(chan struct{})
				p, logs := newPlans(t, src)
				p.OnRecovery(func(uuid.UUID) {
					if stuck {
						<-release
						return
					}
					panic("report")
				})
				start := time.Now()
				for range 2 {
					src.fail(errSource)
					p.InvalidateAll()
					p.Get(t.Context(), a)
					src.fail(nil)
					p.InvalidateAll()
					assert.Empty(t, name(t, p, a))
					assert.Empty(t, name(t, p, b))
					synctest.Wait()
				}
				assert.Zero(t, time.Since(start))
				if !stuck {
					assert.Equal(t, 2, logs.count(`msg="org plan recovery report panicked" org_id=`+a.String()))
				}
				close(release)
			})
		})
	}
}
