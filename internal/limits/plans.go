// Package limits keeps the plans of organizations (Plans) and checks their
// limits (Service): a limit refuses only something new, it never ends access
// that exists.
package limits

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

const (
	sourceTimeout = 2 * time.Second // the longest a caller waits for the source
	errorMemory   = 5 * time.Second // how long a failed source is left alone
)

// errPlansRegistered means a second source of plans.
var errPlansRegistered = errors.New("limits: org plans already registered")

// errSourcePanic stands for a panic of the source.
var errSourcePanic = errors.New("limits: plan source panicked")

// defaultPlan is the plan of every organization when no source is
// registered: every feature, no limits.
func defaultPlan() sdk.Plan {
	return sdk.Plan{Features: sdk.Features(), State: sdk.PlanActive}
}

// Plans caches the plan of each organization until it is invalidated.
//
// ponytail: no eviction, one entry per organization asked for; add an LRU if
// an installation gets organizations by the hundred thousand.
type Plans struct {
	logger *slog.Logger
	open   sdk.Plan // defaultPlan

	mu        sync.RWMutex // guards the fields below and every field of an entry but slot
	source    sdk.OrgPlans
	added     bool                  // AddSource had its one source
	recovered func(orgID uuid.UUID) // OnRecovery; nil: nobody
	entries   map[uuid.UUID]*entry
}

// entry is what is known about the plan of one organization.
type entry struct {
	slot    chan struct{} // holds one token while the source is asked
	plan    sdk.Plan      // the last known plan, if known
	known   bool
	fresh   bool      // nothing changed since plan was asked for
	retryAt time.Time // the source failed: it is not asked before
	gen     uint64    // counts invalidations
	failed  bool      // the source failed since it last answered; an invalidation keeps it
}

// current reports whether e answers without asking the source.
func (e *entry) current() bool { return e.fresh || time.Now().Before(e.retryAt) }

// NewPlans returns an empty cache without a source.
func NewPlans(logger *slog.Logger) *Plans {
	return &Plans{logger: logger, open: defaultPlan(), entries: map[uuid.UUID]*entry{}}
}

// SetSource registers the source of plans the server starts with, nil for
// none; a second one is errPlansRegistered.
func (p *Plans) SetSource(src sdk.OrgPlans) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.source != nil {
		return errPlansRegistered
	}
	p.source = src
	return nil
}

// AddSource registers the source of a module; a second one is
// errPlansRegistered. The source of SetSource stays: src is never asked then.
func (p *Plans) AddSource(src sdk.OrgPlans) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.added {
		return errPlansRegistered
	}
	p.added = true
	if p.source == nil {
		p.source = src
	}
	return nil
}

// OnRecovery registers fn, one for p. It gets each organization whose source
// answers again after a failure: until then callers were told an old plan or
// none. fn runs once per recovery, on its own and without a lock of p, so it
// may use p; nobody waits for it.
func (p *Plans) OnRecovery(fn func(orgID uuid.UUID)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recovered = fn
}

// HasSource reports whether a source of plans is registered.
func (p *Plans) HasSource() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.source != nil
}

// Get returns the plan of orgID; do not change its slice and map. Without a
// source it is defaultPlan. When the source fails, Get returns the last known
// plan; false means that none is known. A cached plan costs no allocation;
// asking the source takes at most 2 s and ends for the caller with ctx. Under
// KnownOnly it is not asked.
func (p *Plans) Get(ctx context.Context, orgID uuid.UUID) (sdk.Plan, bool) {
	p.mu.RLock()
	src, e := p.source, p.entries[orgID]
	if src == nil {
		p.mu.RUnlock()
		return p.open, true
	}
	if e != nil && e.current() {
		defer p.mu.RUnlock()
		return e.plan, e.known
	}
	if ctx.Value(knownOnly{}) != nil {
		defer p.mu.RUnlock()
		if e == nil {
			return sdk.Plan{}, false
		}
		return e.plan, e.known
	}
	p.mu.RUnlock()
	return p.refresh(ctx, src, orgID)
}

type knownOnly struct{}

// KnownOnly is ctx for who holds locks: Get answers with the last known plan and never
// asks the source. Ask for the plan before the first lock, so that it is known.
func KnownOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, knownOnly{}, true)
}

// refresh loads the plan of orgID and returns what is known then. A caller
// whose ctx ends stops waiting; the load goes on for the others.
func (p *Plans) refresh(ctx context.Context, src sdk.OrgPlans, orgID uuid.UUID) (sdk.Plan, bool) {
	e, gen := p.entry(orgID)
	loading, loaded := context.WithTimeout(context.WithoutCancel(ctx), sourceTimeout)
	go func() {
		defer loaded()
		if p.load(loading, src, orgID, e, gen) {
			loaded() // the callers do not wait for the report
			p.reportRecovery(orgID)
		}
	}()
	select {
	case <-loading.Done():
	case <-ctx.Done():
	}
	if err := loading.Err(); errors.Is(err, context.DeadlineExceeded) { // a source that ignores its context is left behind
		p.fail(ctx, orgID, e, gen, err)
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return e.plan, e.known
}

// load asks the source for the plan of e, one load per organization at a
// time. Who waited for another load asks only if that one left e out of date.
// gen is the generation of e when the wait began. recovered means that the
// source answered after it had failed.
func (p *Plans) load(ctx context.Context, src sdk.OrgPlans, orgID uuid.UUID, e *entry, gen uint64) (recovered bool) {
	select {
	case e.slot <- struct{}{}:
		defer func() { <-e.slot }()
	case <-ctx.Done():
		p.fail(ctx, orgID, e, gen, ctx.Err()) // every caller may have given up before
		return false
	}
	p.mu.RLock()
	current := e.current()
	gen = e.gen
	p.mu.RUnlock()
	if current {
		return false
	}
	plan, err := ask(ctx, src, orgID)
	if err != nil {
		p.fail(ctx, orgID, e, gen, err)
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e.plan, e.known, e.fresh, e.retryAt = plan, true, e.gen == gen, time.Time{}
	recovered, e.failed = e.failed, false
	return recovered
}

// reportRecovery runs the callback of OnRecovery; a panic of it is logged.
func (p *Plans) reportRecovery(orgID uuid.UUID) {
	p.mu.RLock()
	fn := p.recovered
	p.mu.RUnlock()
	if fn == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			p.logger.Error("org plan recovery report panicked", "org_id", orgID, "panic", r)
		}
	}()
	fn(orgID)
}

// ask returns a copy of the plan src has for orgID; a panic is an error.
func ask(ctx context.Context, src sdk.OrgPlans, orgID uuid.UUID) (plan sdk.Plan, err error) {
	defer func() {
		if recover() != nil {
			err = errSourcePanic
		}
	}()
	plan, err = src.Plan(ctx, orgID)
	plan.Features, plan.Limits = slices.Clone(plan.Features), maps.Clone(plan.Limits)
	plan.State = cmp.Or(plan.State, sdk.PlanActive)
	return plan, err
}

// fail remembers that the source failed, once for all who waited for it, and
// not when the plan was invalidated since gen: then the next Get asks again.
// A caller saw it fail in either case, unless the plan is fresh by now
// (OnRecovery). The log gets no text of the source: it may hold secrets.
func (p *Plans) fail(ctx context.Context, orgID uuid.UUID, e *entry, gen uint64, err error) {
	p.mu.Lock()
	skip := e.gen != gen || e.current()
	e.failed = e.failed || !e.fresh
	if !skip {
		e.retryAt = time.Now().Add(errorMemory)
	}
	p.mu.Unlock()
	if !skip {
		p.logger.WarnContext(ctx, "org plan unavailable", "org_id", orgID, "cause", cause(err))
	}
}

// cause names the kind of a failure of the source.
func cause(err error) string {
	switch {
	case errors.Is(err, errSourcePanic):
		return "panic"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "error"
}

// entry returns the entry of orgID, a new one if there is none, and its
// generation. It exists before the source is asked, so that InvalidateAll
// reaches a running load.
func (p *Plans) entry(orgID uuid.UUID) (*entry, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entries[orgID]
	if e == nil {
		e = &entry{slot: make(chan struct{}, 1)}
		p.entries[orgID] = e
	}
	return e, e.gen
}

// invalidate makes the next Get ask the source; the plan stays the last known.
func (e *entry) invalidate() {
	e.fresh, e.retryAt = false, time.Time{}
	e.gen++
}

// Invalidate makes the next Get of orgID ask the source again. It wins over
// a load that is running.
func (p *Plans) Invalidate(orgID uuid.UUID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.entries[orgID]; e != nil {
		e.invalidate()
	}
}

// InvalidateAll is Invalidate for every organization.
func (p *Plans) InvalidateAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.entries {
		e.invalidate()
	}
}
