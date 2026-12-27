package gateway

import (
	"context"
	"errors"
)

// await holds s until its gates started it, with its idle limit held: the
// client reads every new wait text, a terminal as a line, a stream through
// its connector (GateNotifier). A refusal is a *GateError; a session that
// ended meanwhile returns its cause.
func (g *gateRun) await(ctx context.Context, s *Session, c Connector) error {
	defer g.holdIdle()()
	shown := ""
	for {
		g.mu.Lock()
		started, refused, text := g.started, g.refused, g.waitText
		g.mu.Unlock()
		switch {
		case errors.Is(refused, ErrGateDenied): // else the client left, and ctx ends as well
			return refused
		case started:
			return nil
		case text != shown:
			if err := showWait(ctx, s, c, text); err != nil {
				return err
			}
			shown = text
		}
		select {
		case <-g.changed:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// showWait shows the wait text msg to the client of s.
func showWait(ctx context.Context, s *Session, c Connector, msg string) error {
	if s.Terminal != nil {
		say(s.Terminal, msg)
		return nil
	}
	return c.(GateNotifier).GateWait(ctx, s, msg) // canWait: a stream can wait only through it
}

// startGated is the gate step of Run before Serve: s waits for its gates
// (await), then its traffic is held while they pause it (wrap). A refusal
// is told to the client and ends s gate_denied; false: s never reaches
// the connector. From here on the client may be written to, so its front
// watches it (watchClient).
func (p *Pipeline) startGated(ctx context.Context, s *Session, c Connector, cancel context.CancelCauseFunc) bool {
	watchClient(ctx)
	g := s.gate
	if g == nil {
		return true
	}
	waiting := p.cfg.Metrics.Gauge("werbot_gateway_gate_waiting", "Gated sessions waiting for their session gates.")
	waiting.Add(1)
	err := g.await(ctx, s, c)
	waiting.Add(-1)
	if ge, ok := errors.AsType[*GateError](err); ok {
		p.gateDenied(ge)
		if s.Terminal != nil {
			say(s.Terminal, ge.Text)
		}
		refuseStream(ctx, s, c, ge.Text)
		cancel(endCause(endGateDenied))
	}
	if err != nil {
		return false
	}
	g.wrap(ctx, s)
	return true
}
