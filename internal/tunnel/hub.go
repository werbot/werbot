package tunnel

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// Hub holds the tunnel streams of this replica by organization and pushes
// fresh snapshots after werbot_org_changed notifications.
type Hub struct {
	// Tests shorten these before the first stream.
	debounce, maxAge, hbTimeout time.Duration

	ctx    context.Context // cancelled by Shutdown
	cancel context.CancelFunc
	gen    atomic.Uint64 // build generation: a newer build wins in a mailbox
	auth   authCache     // mTLS instance checks, dropped by OrgChanged

	mu      sync.Mutex
	h       *Handler
	closed  bool
	streams map[uuid.UUID]map[*stream]struct{} // org -> streams
	timers  map[uuid.UUID]*time.Timer          // org (uuid.Nil: every org) -> refresh that is asked and has not begun
	builds  map[uuid.UUID]*orgBuilds           // org -> its refreshes that run
	backoff map[uuid.UUID]time.Duration        // org -> next retry delay after a failed build
}

// NewHub returns an empty hub; New attaches it to a handler.
func NewHub() *Hub {
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub{debounce: SnapshotDebounce, maxAge: StreamMaxAge, hbTimeout: HeartbeatTimeout, ctx: ctx, cancel: cancel,
		streams: map[uuid.UUID]map[*stream]struct{}{}, timers: map[uuid.UUID]*time.Timer{},
		builds: map[uuid.UUID]*orgBuilds{}, backoff: map[uuid.UUID]time.Duration{}}
}

func (h *Hub) attach(hd *Handler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.h = hd
}

func (h *Hub) logger() *slog.Logger {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.h == nil {
		return slog.Default()
	}
	return h.h.log
}

// OrgChanged drops the cached instance checks of one organization and
// schedules a refresh of its streams ("*": all of them).
func (h *Hub) OrgChanged(payload string) {
	if payload == "*" {
		h.auth.drop(uuid.Nil)
		h.arm(uuid.Nil, false)
		return
	}
	org, err := uuid.Parse(payload)
	if err != nil || org == uuid.Nil {
		h.logger().Warn("tunnel: ignoring org_changed payload", "payload", payload)
		return
	}
	h.auth.drop(org)
	h.arm(org, false)
}

// Resync flushes the instance check cache, refreshes every stream and lets
// each send again what its gateway may have missed; call it after each LISTEN,
// the first included: notifications may have been lost. It never reads the
// database: each stream reads on its own goroutine.
func (h *Hub) Resync() {
	h.auth.reset(true)
	h.OrgChanged("*")
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, set := range h.streams {
		for s := range set {
			s.miss()
		}
	}
}

// Shutdown closes every stream with CodeUnavailable "shutdown" and refuses new ones.
func (h *Hub) Shutdown() {
	h.mu.Lock()
	h.closed = true
	for key, t := range h.timers {
		t.Stop()
		delete(h.timers, key)
	}
	for _, set := range h.streams {
		for s := range set {
			s.close(unavailable("shutdown"))
		}
	}
	h.mu.Unlock()
	h.cancel()
}

func (h *Hub) register(g Gateway, serial string) (*stream, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, unavailable("shutdown")
	}
	s := &stream{gw: g, serial: serial, wake: make(chan struct{}, 1), done: make(chan struct{}), ctl: make(chan ctlMsg, ControlQueueSize)}
	if h.streams[g.OrgID] == nil {
		h.streams[g.OrgID] = map[*stream]struct{}{}
	}
	h.streams[g.OrgID][s] = struct{}{}
	return s, nil
}

func (h *Hub) unregister(s *stream) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.streams[s.gw.OrgID], s)
	if len(h.streams[s.gw.OrgID]) == 0 {
		delete(h.streams, s.gw.OrgID)
		delete(h.backoff, s.gw.OrgID) // a pending retry finds no streams and stops
	}
}

// PoolInterval is how often Run sends every pool its online instances.
const PoolInterval = 60 * time.Second

// Run sends the online instances of every pool with streams on this replica
// once per PoolInterval until ctx ends, then returns nil.
func (hd *Handler) Run(ctx context.Context) error {
	t := time.NewTicker(PoolInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			hd.sendPools(ctx)
		}
	}
}

// sendPools is one Run pass: one OnlineInstances query per pool.
func (hd *Handler) sendPools(ctx context.Context) {
	for pool, ss := range hd.hub.byPool() {
		hd.offerPool(ctx, pool, ss)
	}
}

// offerPool offers the sorted online instances of pool to ss; a failed query
// only logs, the next pass retries.
func (hd *Handler) offerPool(ctx context.Context, pool uuid.UUID, ss []*stream) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	ids, err := hd.d.Pools.OnlineInstances(ctx, pool)
	if err != nil {
		hd.log.Warn("tunnel: online pool instances", "gateway_id", pool, "error", err)
		return
	}
	p := &gatewayv1.PoolInstances{Ids: make([]string, len(ids))}
	for i, id := range ids {
		p.Ids[i] = id.String()
	}
	slices.Sort(p.Ids)
	for _, s := range ss {
		s.offerPool(p)
	}
}

// byPool returns the streams of this replica by pool.
func (h *Hub) byPool() map[uuid.UUID][]*stream {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[uuid.UUID][]*stream{}
	for _, set := range h.streams {
		for s := range set {
			out[s.gw.ID] = append(out[s.gw.ID], s)
		}
	}
	return out
}

func unavailable(msg string) error {
	return connect.NewError(connect.CodeUnavailable, errors.New(msg))
}
