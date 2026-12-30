package tunnel

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

// Refresh limits: one organization's refresh deadline, the longest build retry
// delay, which is also the longest that a running refresh holds up the next one,
// how many organizations a "*" refresh rebuilds at once, how many
// pools of one organization build at once and how many of its streams
// re-authenticate at once.
// ponytail: a "*" refresh runs up to refreshParallel*poolParallel = 32 database
// calls at once, whatever the pgxpool size (default max(4, NumCPU)), so user
// RPCs (AuthenticateUser, StartSession) can queue behind it. If multi-org load
// (parked P3) shows that, pass pool.Config().MaxConns to NewHub and cap
// refreshParallel at max(1, MaxConns/(2*poolParallel)).
const (
	refreshTimeout  = 10 * time.Second
	maxRetryDelay   = 5 * time.Second
	refreshParallel = 8
	poolParallel    = 4
	authParallel    = 4
)

// orgBuilds are the running refreshes of one organization: one, or two when the first
// takes longer than maxRetryDelay, never three.
type orgBuilds struct {
	turn   <-chan struct{} // closed when the newest one ended or has run for maxRetryDelay
	places chan struct{}   // a place is taken until its refresh has really ended
}

// arm starts the refresh timer of key unless a refresh is already asked and has not
// begun: that one will read the change. A retry waits debounce, then twice as long after
// each failure, up to maxRetryDelay; it is dropped once the organization has no streams left.
func (h *Hub) arm(key uuid.UUID, retry bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.timers[key] != nil || retry && h.streams[key] == nil {
		return
	}
	delay := h.debounce
	if retry {
		delay = max(h.backoff[key], h.debounce)
		h.backoff[key] = min(2*delay, maxRetryDelay)
	}
	run := func() { h.refresh(key) }
	if key == uuid.Nil {
		run = h.refreshAll
	}
	h.timers[key] = time.AfterFunc(delay, run)
}

// refreshAll refreshes every organization, up to refreshParallel at once. It leaves out
// those of which a refresh is asked already.
func (h *Hub) refreshAll() {
	h.mu.Lock()
	delete(h.timers, uuid.Nil)
	orgs := slices.Collect(maps.Keys(h.streams))
	h.mu.Unlock()
	var g errgroup.Group
	g.SetLimit(refreshParallel)
	for _, org := range orgs {
		g.Go(func() error {
			if h.ask(org) {
				h.refresh(org)
			}
			return nil
		})
	}
}

// ask marks a refresh of org as asked, for a caller that runs it now; false: one is.
func (h *Hub) ask(org uuid.UUID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.timers[org] != nil {
		return false
	}
	h.timers[org] = time.NewTimer(0) // only a mark, nobody reads it
	return true
}

// refresh runs the asked refresh of org: it re-authenticates and re-snapshots its streams
// when the running one ended or has run for maxRetryDelay. An organization whose build
// failed is re-armed, so it never keeps a stale snapshot.
func (h *Hub) refresh(org uuid.UUID) {
	b := h.place(org)
	turn, end := context.WithTimeout(h.ctx, maxRetryDelay)
	defer end()
	h.mu.Lock()
	delete(h.timers, org) // from here on a change asks for the next refresh, as this one may read before it
	b.turn, h.builds[org] = turn.Done(), b
	hd, ss := h.h, slices.Collect(maps.Keys(h.streams[org]))
	gen := h.gen.Add(1)
	h.mu.Unlock()
	stuck := time.AfterFunc(refreshTimeout+maxRetryDelay, func() {
		h.logger().Error("tunnel: a snapshot build goes on after its time limit, two of them stop the snapshots of the organization",
			"org_id", org, "ran", refreshTimeout+maxRetryDelay)
	})
	defer stuck.Stop()
	ctx, cancel := context.WithTimeout(h.ctx, refreshTimeout)
	ok := hd.refreshOrg(ctx, org, ss, gen) // no streams, maybe no handler yet: it does nothing
	cancel()
	if !ok {
		h.arm(org, true)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if ok {
		delete(h.backoff, org)
	}
	<-b.places
	if len(b.places) == 0 {
		delete(h.builds, org)
	}
}

// place waits for the turn of the asked refresh of org and takes its place. Only one refresh
// of org waits, as further changes find it in timers.
func (h *Hub) place(org uuid.UUID) *orgBuilds {
	h.mu.Lock()
	b := h.builds[org]
	h.mu.Unlock()
	if b == nil {
		b = &orgBuilds{places: make(chan struct{}, 2)}
	} else {
		<-b.turn // Shutdown ends it too
	}
	b.places <- struct{}{}
	return b
}
