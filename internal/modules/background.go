package modules

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// leaderStop bounds the wait for stopping leaders, and Queues().Remove the
// wait for running jobs.
const leaderStop = 10 * time.Second

// background is the background work of one module: registered in Init,
// running only while the module grant enforces.
type background struct {
	// Registered in Init.
	workers  bool // a worker is registered: the module needs its queue
	periodic []*river.PeriodicJob
	leaders  []leaderFn
	hooks    []func(ctx context.Context)
	// periodicKinds are the kinds of periodic: system kinds, which Jobs.Insert
	// takes without an organization.
	periodicKinds []string

	client atomic.Pointer[river.Client[pgx.Tx]] // set by Start

	mu      sync.Mutex
	ctx     context.Context // Start's; nil before Start
	running bool
	queued  bool // River may hold a local producer of the queue
	handles []rivertype.PeriodicJobHandle
	cancel  context.CancelFunc // of the running leaders
	// leading has the done channels of the leader runs not yet ended: a run
	// that outlived its stop stays here until it ends.
	leading []chan struct{}
}

// OnLicenseChange registers fn, which runs after each license change while
// the module is granted.
func (m *module) OnLicenseChange(fn func(ctx context.Context)) {
	m.mustInit("OnLicenseChange")
	m.bg.hooks = append(m.bg.hooks, fn)
}

// Start hands client the module jobs and applies the license: it starts the
// background work of every granted module and runs their license hooks.
// Call it once, after Init and after client.Start (an unstarted client
// would start the module producers from a paused queue). When ctx ends the
// leaders stop and a background wait logs those still running after 10 s;
// client stops the queues itself. It returns the errors of starting.
func (h *Host) Start(ctx context.Context, client *river.Client[pgx.Tx]) error {
	for _, m := range h.mods {
		m.bg.client.Store(client)
		m.bg.mu.Lock()
		m.bg.ctx = ctx
		m.bg.mu.Unlock()
	}
	context.AfterFunc(ctx, h.waitLeaders)
	err := h.toggle(ctx)
	h.runHooks(ctx)
	return err
}

// Apply starts or stops the background work of each module whose grant
// changed, then runs the license hooks of the granted modules. Call it
// after each license change; it does nothing before Start or after its ctx.
func (h *Host) Apply(ctx context.Context) {
	h.Retry(ctx)
	h.runHooks(ctx)
}

// Retry is Apply without the license hooks: it starts a granted module
// whose start failed. Call it after each license reload that changed
// nothing; a module already in step with its grant is left alone.
func (h *Host) Retry(ctx context.Context) {
	if err := h.toggle(ctx); err != nil {
		h.cfg.Logger.Error("module background", "err", err)
	}
}

// toggle switches the modules concurrently: a stop waiting for a module's
// running job delays no other module.
func (h *Host) toggle(ctx context.Context) error {
	var wg sync.WaitGroup
	errs := make([]error, len(h.mods))
	for i, m := range h.mods {
		wg.Go(func() {
			if err := m.toggle(ctx); err != nil {
				errs[i] = fmt.Errorf("module %q: %w", m.m.Name, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (h *Host) runHooks(ctx context.Context) {
	for _, m := range h.mods {
		m.runHooks(ctx)
	}
}

// waitLeaders waits up to leaderStop for the leaders of every module to stop.
func (h *Host) waitLeaders() {
	deadline := time.Now().Add(leaderStop)
	for _, m := range h.mods {
		m.bg.mu.Lock()
		runs := slices.Clone(m.bg.leading)
		m.bg.mu.Unlock()
		if !ended(runs, time.Until(deadline)) {
			m.logger.Error("module leaders did not stop")
		}
	}
}

// live reports whether Start ran and its ctx goes on. Call it under mu.
func (b *background) live() bool { return b.ctx != nil && b.ctx.Err() == nil }

// toggle starts the work of a newly granted module and stops it on grant
// loss. A failed start leaves the module stopped.
func (m *module) toggle(ctx context.Context) error {
	b := &m.bg
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.live() || m.grant().Enforce == b.running {
		return nil
	}
	if b.running {
		b.running = false
		return m.stop(ctx)
	}
	if err := m.start(ctx); err != nil {
		return err
	}
	b.running = true
	return nil
}

func (m *module) runHooks(ctx context.Context) {
	b := &m.bg
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.live() || !m.grant().Enforce {
		return
	}
	for _, fn := range b.hooks {
		m.runHook(ctx, fn)
	}
}

func (m *module) runHook(ctx context.Context, fn func(context.Context)) {
	defer func() {
		if r := recover(); r != nil {
			m.logger.Error("module license hook panic", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	fn(ctx)
}

// start adds the module queue (afresh: a stop removed it) and resumes it
// for every replica, adds the periodic jobs and runs the leaders. When the
// queue fails, nothing starts.
func (m *module) start(ctx context.Context) error {
	b := &m.bg
	client := b.client.Load()
	if b.workers {
		if err := m.addQueue(ctx, client); err != nil {
			return err
		}
	}
	for _, j := range b.periodic {
		b.handles = append(b.handles, client.PeriodicJobs().Add(j))
	}
	if len(b.leaders) == 0 {
		b.cancel = func() {}
		return nil
	}
	lctx, cancel := context.WithCancel(b.ctx)
	var wg sync.WaitGroup
	for _, l := range b.leaders {
		wg.Go(func() { m.lead(lctx, l) })
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	b.cancel, b.leading = cancel, append(slices.DeleteFunc(b.leading, closed), done)
	return nil
}

// addQueue adds the local producer and resumes the queue; on failure it
// removes the producer again, so the next start begins afresh.
func (m *module) addQueue(ctx context.Context, client *river.Client[pgx.Tx]) error {
	if m.bg.queued { // a stop or start left a producer behind
		if err := m.removeQueue(ctx, client); err != nil {
			return err
		}
	}
	m.bg.queued = true // Add may register the producer even when it fails
	err := client.Queues().Add(m.queue(), river.QueueConfig{MaxWorkers: cmp.Or(m.m.Workers, 2)})
	if err == nil {
		err = client.QueueResume(ctx, m.queue(), nil)
	}
	if err != nil {
		return errors.Join(err, m.removeQueue(ctx, client))
	}
	return nil
}

// stop stops the leaders, removes the periodic jobs, pauses the module
// queue for every replica and removes its local producer.
func (m *module) stop(ctx context.Context) error {
	b := &m.bg
	b.cancel()
	client := b.client.Load()
	if len(b.handles) > 0 {
		client.PeriodicJobs().RemoveMany(b.handles)
		b.handles = nil
	}
	var errs []error
	if b.queued {
		errs = append(errs, client.QueuePause(ctx, m.queue(), nil), m.removeQueue(ctx, client))
	}
	if !ended(b.leading, leaderStop) {
		errs = append(errs, errors.New("leaders did not stop"))
	}
	return errors.Join(errs...)
}

// removeQueue stops the local producer, waiting up to leaderStop for
// running jobs; a producer River does not hold counts as removed.
func (m *module) removeQueue(ctx context.Context, client *river.Client[pgx.Tx]) error {
	rctx, cancel := context.WithTimeout(ctx, leaderStop)
	defer cancel()
	if err := client.Queues().Remove(rctx, m.queue()); err != nil && !errors.Is(err, &river.QueueNotFoundError{}) {
		return err
	}
	m.bg.queued = false
	return nil
}

func closed(done chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// ended waits up to d for every run and reports whether all ended.
func ended(runs []chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for _, done := range runs {
		select {
		case <-done:
		case <-timer.C:
			return false
		}
	}
	return true
}
