package app

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/werbot/werbot/internal/gateway"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/internal/tunnel"
)

// heldText is what a gateway, a new gateway and a client of the relay get from a held server.
const heldText = gateway.HeldText

// hold keeps a server from acting by itself until its installation may act. The
// UI, the API, sign-in and the license work meanwhile, and jobs wait in the queue.
//
// It has three places, and whatever acts without a user belongs behind one of
// them: River and the background work of the modules (start), the gateway tunnel
// (tunnel) and new gateways (holdEnroll). The other goroutines of serve run in a held
// server too, for none of them reaches anything outside the installation by itself:
// the relay, the NOTIFY listener with its reloaders, the license reloader, the look
// for secrets to reseal, which only queues jobs, the hourly look at the installation,
// which only logs, the embedded gateway, which has no rules to act on without the
// tunnel, and the HTTP servers. A request still does what it asks for, also outside: a
// sign-in, the refresh of a token, the check of a bucket. A module that moves money
// asks Host.Held and refuses.
//
// A nil hold holds nothing.
type hold struct {
	wait    func(context.Context) bool
	since   time.Time // of the stop, which may be older than this process
	over    atomic.Bool
	settled chan struct{} // closed once nothing starts any more
	failed  chan error    // why the start after the wait failed
}

// newHold holds until wait reports true; false means that its context ended.
func newHold(wait func(context.Context) bool) *hold {
	return &hold{wait: wait, settled: make(chan struct{}), failed: make(chan error, 1)}
}

// begin decides with o.Hold whether s is held, then starts its background work or lets
// it wait. o.Hold may record the marks of the installation. All ports of serve are open
// by then, so a start that fails for a taken port has recorded nothing.
func (o serveOpts) begin(ctx, pctx context.Context, host *hostmodules.Host, s *services, hub *tunnel.Hub, reg *metrics.Registry) (<-chan struct{}, error) {
	if o.Hold != nil {
		var err error
		if s.hold, err = o.Hold(ctx); err != nil {
			return nil, err
		}
	}
	s.hold.measure(reg)
	return startBackground(ctx, pctx, host, s, hub)
}

// measure registers the metrics of h.
func (h *hold) measure(reg *metrics.Registry) {
	reg.GaugeFunc("werbot_outbound_stopped", "1 while this server is held: it does nothing by itself.", func() int64 {
		if h.held() {
			return 1
		}
		return 0
	})
	reg.GaugeFunc("werbot_outbound_stopped_seconds", "Seconds since the installation was stopped, 0 on a server that acts.", func() int64 {
		if h.held() {
			return int64(time.Since(h.since).Seconds())
		}
		return 0
	})
}

func (h *hold) held() bool { return h != nil && !h.over.Load() }

// text is heldText while the server is held, else "".
func (h *hold) text() string {
	if h.held() {
		return heldText
	}
	return ""
}

// start runs run: at once and with its error, or, in a held server, once the wait
// is over. Then an error goes to failure, and only a run that worked opens the
// tunnel. ctx ends when the process begins to stop: from then on run does not begin.
func (h *hold) start(ctx context.Context, run func() error) error {
	if h == nil {
		return run()
	}
	go func() {
		defer close(h.settled)
		if !h.wait(ctx) || ctx.Err() != nil {
			return
		}
		if err := run(); err != nil {
			h.failed <- err
			return
		}
		h.over.Store(true)
	}()
	return nil
}

// failure gets the error of a start after the wait.
func (h *hold) failure() <-chan error {
	if h == nil {
		return nil
	}
	return h.failed
}

// settle waits, until ctx ends, for a start that is under way. The context of start
// must have ended.
func (h *hold) settle(ctx context.Context) {
	if h == nil {
		return
	}
	select {
	case <-h.settled:
	case <-ctx.Done():
	}
}

// outbound is what GetFeatures says about the hold (system.Config).
func (s *services) outbound() (held bool, st *system.Standing) {
	if s.standing != nil {
		st = s.standing()
	}
	return s.hold.held(), st
}
