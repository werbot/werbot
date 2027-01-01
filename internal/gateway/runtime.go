package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// Runtime is the bridge between the pipeline and the modules' GatewayHost:
// the module parts of the last applied snapshot, the modules' snapshot
// callbacks and the modules unavailable on this instance. A nil *Runtime has
// no parts and no unavailable module, and ignores snapshots.
type Runtime struct {
	parts       atomic.Pointer[map[string][]byte]
	partsNew    atomic.Pointer[[32]byte]    // newPartsSum: the digest of parts; nil: no module reads them
	partsDone   atomic.Pointer[[32]byte]    // partsSum: the digest of the parts the callbacks last ran on
	applying    atomic.Pointer[callbackRun] // the callbacks of the last snapshot; nil: they have run
	unavailable atomic.Pointer[map[string]bool]
	calls       atomic.Pointer[tunnelClient]   // the tunnel of Call; nil: none yet
	reports     atomic.Pointer[reportSink]     // the spool of Report; nil: none yet
	issuers     atomic.Pointer[[]Issuer]       // the credential issuers, in the order added; nil: none
	gateList    atomic.Pointer[[]Gate]         // the session gates, in the order added; nil: none
	filterList  atomic.Pointer[[]OutputFilter] // the output filters, in the order added; nil: none
	pipe        atomic.Pointer[Pipeline]       // the pipeline of the module services; nil: none yet

	mu        sync.Mutex
	callbacks []snapshotCallback // in the order added

	reg *metrics.Registry
	log *slog.Logger
}

// callbackRun is the callbacks of one snapshot, from its parts on.
type callbackRun struct {
	since time.Time
	done  chan struct{} // closed once they have run
}

// snapshotCallback is a module's OnSnapshot callback.
type snapshotCallback struct {
	module string
	fn     func(ctx context.Context) error
}

// NewRuntime returns a Runtime without parts whose metrics go to reg.
func NewRuntime(reg *metrics.Registry, logger *slog.Logger) *Runtime {
	rt := &Runtime{reg: reg, log: logger}
	reg.GaugeFunc("werbot_gateway_module_updates_stuck", "1 while the modules have not applied the last snapshot after 6 seconds: new sessions are refused.", func() int64 {
		if rt.updatesStuck() {
			return 1
		}
		return 0
	})
	return rt
}

// moduleStuckAfter is when module callbacks that still run count as stuck: a
// second after their deadline, which lets one that keeps to it end.
const moduleStuckAfter = moduleSnapshotTimeout + time.Second

// updatesStuck reports whether the module callbacks of the last snapshot run for
// moduleStuckAfter: every new session is refused until they end (awaitCallbacks).
func (rt *Runtime) updatesStuck() bool {
	if rt == nil {
		return false
	}
	run := rt.applying.Load()
	return run != nil && time.Since(run.since) >= moduleStuckAfter
}

// SnapshotPart returns the part name of the last applied snapshot; nil: none.
func (rt *Runtime) SnapshotPart(name string) []byte {
	if rt == nil {
		return nil
	}
	if m := rt.parts.Load(); m != nil {
		return (*m)[name]
	}
	return nil
}

// OnSnapshot adds fn of module, run after each applied snapshot; a nil
// Runtime ignores it.
func (rt *Runtime) OnSnapshot(module string, fn func(ctx context.Context) error) {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.callbacks = append(rt.callbacks, snapshotCallback{module: module, fn: fn})
}

// Unavailable reports whether module failed with the last applied snapshot:
// its part failed on the server or one of its callbacks failed.
func (rt *Runtime) Unavailable(module string) bool {
	if rt == nil {
		return false
	}
	m := rt.unavailable.Load()
	return m != nil && (*m)[module]
}

// Available is modules without the unavailable ones, in their order.
func (rt *Runtime) Available(modules []string) []string {
	return slices.DeleteFunc(slices.Clone(modules), rt.Unavailable)
}

// applyParts stores the parts of s before its Policy: a module whose part
// failed on the server keeps its previous part. It and a module still
// unavailable from the last callbacks are unavailable from now on. A session
// waits for the callbacks (awaitCallbacks) from here on.
func (rt *Runtime) applyParts(s *gatewayv1.Snapshot) {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	read := len(rt.callbacks) > 0
	if read {
		rt.applying.Store(&callbackRun{since: time.Now(), done: make(chan struct{})})
	}
	rt.mu.Unlock()
	parts, down := rt.partsOf(s)
	rt.parts.Store(&parts)
	if read || rt.gates() != nil || rt.filters() != nil || rt.issuersOf() != nil { // else no session has rules of these parts
		sum := digestParts(parts)
		rt.partsNew.Store(&sum)
	}
	if old := rt.unavailable.Load(); old != nil {
		maps.Copy(down, *old)
	}
	rt.setUnavailable(down)
}

// runCallbacks runs the callbacks after the Policy of s, in the order added
// (a panic is recovered); a module whose part failed gets none. It and a
// module whose callback failed are unavailable until the next snapshot. The one
// that runs after moduleStuckAfter is logged.
func (rt *Runtime) runCallbacks(ctx context.Context, s *gatewayv1.Snapshot) {
	if rt == nil {
		return
	}
	down := failedOf(s)
	rt.mu.Lock()
	callbacks := slices.Clone(rt.callbacks)
	rt.mu.Unlock()
	var running atomic.Value // string: the module whose callback runs
	defer time.AfterFunc(moduleStuckAfter, func() {
		rt.log.Error("gateway: module snapshot callback does not end, new sessions are refused", "module", running.Load())
	}).Stop()
	for _, cb := range callbacks {
		running.Store(cb.module)
		if !down[cb.module] && !rt.run(ctx, cb) {
			down[cb.module] = true
		}
	}
	rt.setUnavailable(down)
	rt.partsDone.Store(rt.partsNew.Load())
	if run := rt.applying.Swap(nil); run != nil {
		close(run.done)
	}
}

// awaitCallbacks returns once the module callbacks of the last applied
// snapshot have run. A session that has loaded a Policy calls it before it
// asks a module, so the module knows the snapshot of that Policy or a later
// one. It is ErrNotReady after moduleSnapshotTimeout and the cause of ctx when
// the client leaves; without callbacks it never waits.
func (rt *Runtime) awaitCallbacks(ctx context.Context) error {
	if rt == nil {
		return nil
	}
	run := rt.applying.Load()
	if run == nil {
		return nil
	}
	late := time.NewTimer(moduleSnapshotTimeout)
	defer late.Stop()
	select {
	case <-run.done:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-late.C:
		rt.log.Warn("session: refused, the modules have not applied the last snapshot", "timeout", moduleSnapshotTimeout)
		return fmt.Errorf("%w: the modules have not applied the last snapshot", ErrNotReady)
	}
}

// partsSum is the digest of the module parts the snapshot callbacks last
// ran on; zero before any snapshot and for a nil Runtime. A session that
// opened on another digest may hold an output filter or gate of older
// module rules.
func (rt *Runtime) partsSum() [32]byte {
	if rt == nil {
		return [32]byte{}
	}
	return sumOf(&rt.partsDone)
}

// newPartsSum is partsSum of the last applied snapshot, also before its
// callbacks have run.
func (rt *Runtime) newPartsSum() [32]byte {
	if rt == nil {
		return [32]byte{}
	}
	return sumOf(&rt.partsNew)
}

func sumOf(p *atomic.Pointer[[32]byte]) [32]byte {
	if sum := p.Load(); sum != nil {
		return *sum
	}
	return [32]byte{}
}

// digestParts is the SHA-256 of parts: each name and part, length-prefixed,
// in name order. The part of the rotation module is left out: it changes with
// every attempt to rotate a password, and no rule of a session is in it.
func digestParts(parts map[string][]byte) [32]byte {
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(parts)) {
		if name == string(sdk.FeatureRotation) {
			continue
		}
		for _, b := range [][]byte{[]byte(name), parts[name]} {
			_ = binary.Write(h, binary.BigEndian, uint64(len(b))) // a hash never fails
			h.Write(b)
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// setUnavailable makes down the unavailable modules, gauges included.
func (rt *Runtime) setUnavailable(down map[string]bool) {
	if old := rt.unavailable.Swap(&down); old != nil {
		for name := range *old {
			rt.gauge(name).Set(0)
		}
	}
	for name := range down {
		rt.gauge(name).Set(1)
	}
}

// partsOf is the parts of s with the previous part of each module whose part
// failed, and those modules.
func (rt *Runtime) partsOf(s *gatewayv1.Snapshot) (map[string][]byte, map[string]bool) {
	parts := maps.Clone(s.GetModuleParts())
	if parts == nil {
		parts = map[string][]byte{}
	}
	failed := failedOf(s)
	for name := range failed {
		if prev := rt.SnapshotPart(name); prev != nil {
			parts[name] = prev
		}
	}
	return parts, failed
}

// failedOf is the modules whose part failed on the server for s.
func failedOf(s *gatewayv1.Snapshot) map[string]bool {
	failed := map[string]bool{}
	for _, name := range s.GetFailedParts() {
		failed[name] = true
	}
	return failed
}

// run runs cb and reports whether it succeeded; a failure is logged.
func (rt *Runtime) run(ctx context.Context, cb snapshotCallback) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			rt.log.Error("gateway: module snapshot callback panicked", "module", cb.module, "panic", r)
			ok = false
		}
	}()
	if err := cb.fn(ctx); err != nil {
		rt.log.Error("gateway: module snapshot callback failed", "module", cb.module, "error", err)
		return false
	}
	return true
}

func (rt *Runtime) gauge(module string) *metrics.Gauge {
	return rt.reg.Gauge("werbot_gateway_module_unavailable", "1 while the module is unavailable on this instance.", "module", module)
}
