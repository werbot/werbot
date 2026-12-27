package app

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/werbot/werbot/internal/platform/config"
)

// heldText is what a gateway and a new gateway get from a held server.
const heldText = "Werbot is waiting for its operator to confirm this installation, contact your administrator"

// hold keeps a server from acting by itself until its installation may act. The
// UI, the API, sign-in and the license work meanwhile, and jobs wait in the queue.
//
// It has three places, and whatever acts without a user belongs behind one of
// them: River and the background work of the modules (start), the gateway tunnel
// (tunnel) and new gateways (enroll). The other goroutines of serve run in a held
// server too, for none of them reaches anything outside the installation by itself:
// the relay, the NOTIFY listener with its reloaders, the license reloader, the look
// for secrets to reseal, which only queues jobs, the embedded gateway, which has no
// rules to act on without the tunnel, and the HTTP servers. A request still does what
// it asks for, also outside: a sign-in, the refresh of a token, the check of a bucket.
//
// A nil hold holds nothing.
type hold struct {
	wait    func(context.Context) bool
	over    atomic.Bool
	settled chan struct{} // closed once nothing starts any more
	failed  chan error    // why the start after the wait failed
}

// newHold holds until wait reports true; false means that its context ended. A nil
// wait gives a nil hold.
func newHold(wait func(context.Context) bool) *hold {
	if wait == nil {
		return nil
	}
	return &hold{wait: wait, settled: make(chan struct{}), failed: make(chan error, 1)}
}

// holdOf is the wait of newHold for a server with cfg.
func holdOf(cfg config.Config, logger *slog.Logger) func(context.Context) bool {
	if !cfg.OutboundOff {
		return nil
	}
	logger.Warn("WERBOT_OUTBOUND is off: sessions, mail, background jobs and deletions are stopped until the server starts without it")
	return func(ctx context.Context) bool { <-ctx.Done(); return false }
}

func (h *hold) held() bool { return h != nil && !h.over.Load() }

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
